package traces

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	colltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Name is the runner service name for Langfuse export.
const Name = "langfuse"

// look is the queue poll interval and lastSend is the shutdown flush budget.
const (
	look     = time.Second
	lastSend = 10 * time.Second
)

// Retry backoff bounds for failed export batches.
const (
	firstWait   = time.Second
	longestWait = time.Minute
)

// Disk spool limits per profile.
const (
	spoolMost = 64 << 20
	spoolAge  = 7 * 24 * time.Hour
)

// File extensions for spooled OTLP span batches and media sidecars.
const (
	spanExt  = ".otlp"
	mediaExt = ".media"
)

// batch stores serialized export spans, pending media uploads, and retry state.
type batch struct {
	spans   []*tracepb.Span
	uploads []upload
	// Creation time, attempt count, next retry time, and spool file path if persisted.
	made  time.Time
	tries int
	next  time.Time
	file  string
}

func (t *Traces) Sources() []runner.Source {
	return nil
}

// Service returns runner metadata for the Langfuse exporter, ordered last so final turn events flush.
func (t *Traces) Service() runner.Service {
	return runner.Service{Name: Name, Title: "Langfuse", About: "Exports session traces to Langfuse for enabled profiles",
		Limit: lastSend + 5*time.Second, Last: true}
}

// Start runs the periodic export loop until ctx cancels, then flushes pending spans and spools leftovers to disk. Every profile's
// standing moves when the loop starts and when it ends, since it says whether the export service runs.
func (t *Traces) Start(ctx context.Context, _ *runner.Runner) error {
	t.moved("")
	defer t.moved("")
	t.restore()
	for {
		timer := time.NewTimer(look)
		select {
		case <-ctx.Done():
			timer.Stop()
			t.ending()
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), lastSend)
			t.pass(last, true)
			cancel()
			t.spool()
			t.tell()
			return nil
		case <-t.wake:
			timer.Stop()
		case <-timer.C:
		}
		t.mu.Lock()
		t.sweep()
		t.mu.Unlock()
		t.pass(ctx, false)
		t.tell()
	}
}

// pass exports due batches for all profiles with pending data (or all data when now is true).
func (t *Traces) pass(ctx context.Context, now bool) {
	t.mu.Lock()
	var names []string
	for name, waiting := range t.waiting {
		if len(waiting) > 0 {
			names = append(names, name)
		}
	}
	for name, batches := range t.batches {
		if len(batches) > 0 && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	t.mu.Unlock()
	slices.Sort(names)
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		t.send(ctx, name, now)
	}
}

// Send immediately flushes all queued and retrying observations for profile.
func (t *Traces) Send(ctx context.Context, profile string) (int, error) {
	return t.send(ctx, profile, true)
}

// Stop flushes pending observations for profile while its configuration and keys are still in place.
func (t *Traces) Stop(profile string) error {
	if profile == "" {
		return nil
	}
	base := context.Background()
	if t.runs != nil {
		base = t.runs.Context()
	}
	ctx, cancel := context.WithTimeout(base, lastSend)
	defer cancel()
	_, _ = t.send(ctx, profile, true)
	t.tell()
	return nil
}

// send batches waiting observations and posts due batches for profile, discarding queued data if tracing is off.
func (t *Traces) send(ctx context.Context, profile string, now bool) (int, error) {
	cfg := t.config.In(profile)
	target := Of(cfg)
	if !target.On {
		t.discard(profile)
		return 0, errors.New(target.Off)
	}
	t.write(cfg, target, profile, now)
	due := t.due(profile, now)
	sent := 0
	var last error
	for i, b := range due {
		took, err := t.post(ctx, cfg, target, profile, b)
		sent += took
		if err == nil {
			continue
		}
		last = err
		if failure, ok := errors.AsType[*refusal](err); ok && failure.status == 0 {
			// Stop remaining batches on transport failure so they retry together.
			t.requeue(profile, due[i+1:])
			break
		}
	}
	if sent > 0 {
		say(target, profile, "Langfuse accepted "+strs.Count(sent, "observation"))
	}
	return sent, last
}

// write drains waiting observations for profile into OTLP batches when full, stale, or forced.
func (t *Traces) write(cfg *config.Config, target Target, profile string, now bool) {
	size := max(cfg.GetInt(langfuseconfig.Batch), 1)
	t.mu.Lock()
	waiting := t.waiting[profile]
	if len(waiting) == 0 || !now && len(waiting) < size && time.Since(waiting[0].end) < cfg.GetDuration(langfuseconfig.Interval) {
		t.mu.Unlock()
		return
	}
	delete(t.waiting, profile)
	// Snapshot trace metadata so concurrent hook updates do not race.
	traces := make([]trace, len(waiting))
	for i, o := range waiting {
		traces[i] = *o.trace
	}
	t.mu.Unlock()
	known := status.Secrets(cfg)
	var batches []*batch
	for start := 0; start < len(waiting); start += size {
		end := min(start+size, len(waiting))
		c := &capturer{mode: target.Capture, chars: target.Chars, depth: target.Depth, known: known, media: target.Media, profile: profile}
		b := &batch{made: time.Now()}
		for i := start; i < end; i++ {
			b.spans = append(b.spans, c.spanOf(waiting[i], traces[i], target))
		}
		b.uploads = c.uploads
		batches = append(batches, b)
	}
	t.mu.Lock()
	t.batches[profile] = append(t.batches[profile], batches...)
	t.mu.Unlock()
	t.moved(profile)
}

// due extracts batches ready for export and drops batches that exceeded the retry window.
func (t *Traces) due(profile string, now bool) []*batch {
	retry := t.config.In(profile).GetDuration(langfuseconfig.Retry)
	t.mu.Lock()
	var out, kept, expired []*batch
	for _, b := range t.batches[profile] {
		switch {
		case b.tries > 0 && time.Since(b.made) > retry:
			expired = append(expired, b)
		case now || !time.Now().Before(b.next):
			out = append(out, b)
		default:
			kept = append(kept, b)
		}
	}
	t.batches[profile] = kept
	dropped := 0
	for _, b := range expired {
		dropped += len(b.spans)
		t.held -= len(b.spans)
	}
	if dropped > 0 {
		t.countsOf(profile).Dropped += int64(dropped)
		t.happened = append(t.happened, Happened{Kind: HappenedDropped, Profile: profile, Count: dropped})
	}
	t.mu.Unlock()
	for _, b := range expired {
		forget(b.file)
	}
	if len(expired) > 0 {
		t.moved(profile)
	}
	return out
}

// requeue restores unsent batches behind the head batch so oldest batches stay first.
func (t *Traces) requeue(profile string, batches []*batch) {
	if len(batches) == 0 {
		return
	}
	t.mu.Lock()
	t.batches[profile] = slices.Insert(t.batches[profile], min(1, len(t.batches[profile])), batches...)
	t.mu.Unlock()
}

// discard drops all queued, retrying, and spooled data when tracing is disabled.
func (t *Traces) discard(profile string) {
	t.mu.Lock()
	dropped := len(t.waiting[profile])
	var files []string
	for _, b := range t.batches[profile] {
		dropped += len(b.spans)
		files = append(files, b.file)
	}
	delete(t.waiting, profile)
	delete(t.batches, profile)
	t.held -= dropped
	if dropped > 0 {
		t.countsOf(profile).Dropped += int64(dropped)
		t.happened = append(t.happened, Happened{Kind: HappenedDropped, Profile: profile, Count: dropped})
	}
	t.mu.Unlock()
	for _, file := range files {
		forget(file)
	}
	left := spooled(t.config.In(profile))
	for _, file := range left {
		forget(file)
	}
	if dropped > 0 || len(files) > 0 || len(left) > 0 {
		t.moved(profile)
	}
}

// post delivers one batch to Langfuse, updates counters, splits oversized payloads, and schedules retries.
func (t *Traces) post(ctx context.Context, cfg *config.Config, target Target, profile string, b *batch) (int, error) {
	defer t.moved(profile)
	rejected, err := deliver(ctx, cfg, target, b.spans)
	spans := len(b.spans)
	now := time.Now()
	t.mu.Lock()
	counts := t.countsOf(profile)
	counts.Tried = now
	if err == nil {
		took := max(spans-int(rejected), 0)
		counts.Sent += int64(took)
		counts.Refused += rejected
		counts.Last, counts.Failure, counts.Keys = now, "", false
		t.held -= spans
		t.mu.Unlock()
		forget(b.file)
		if target.Media {
			for _, u := range b.uploads {
				uploaded := t.upload(ctx, cfg, target, u)
				t.mu.Lock()
				if uploaded == nil {
					counts.Uploads++
				} else {
					counts.UploadFails++
					log.Warn().Str("profile", profile).Str("problem", uploaded.Error()).Msg("Failed to upload trace media to Langfuse")
				}
				t.mu.Unlock()
			}
		}
		return took, nil
	}
	failure, _ := errors.AsType[*refusal](err)
	counts.Failures++
	was := counts.Failure
	counts.Failure = err.Error()
	switch {
	case failure != nil && (failure.status == http.StatusUnauthorized || failure.status == http.StatusForbidden):
		counts.Keys = true
		counts.Refused += int64(spans)
		t.held -= spans
		t.happened = append(t.happened, Happened{Kind: HappenedRefused, Profile: profile, Status: failure.status, Count: spans})
		t.mu.Unlock()
		forget(b.file)
	case failure != nil && failure.status == http.StatusRequestEntityTooLarge && spans > 1:
		half := spans / 2
		first := &batch{spans: b.spans[:half], made: b.made}
		second := &batch{spans: b.spans[half:], made: b.made}
		// Partition media uploads into the split batch that contains their span.
		for _, u := range b.uploads {
			if named(first.spans, u.Span) {
				first.uploads = append(first.uploads, u)
			} else {
				second.uploads = append(second.uploads, u)
			}
		}
		t.batches[profile] = append([]*batch{first, second}, t.batches[profile]...)
		t.mu.Unlock()
		forget(b.file)
	case failure != nil && !retried(err):
		counts.Refused += int64(spans)
		t.held -= spans
		t.happened = append(t.happened, Happened{Kind: HappenedRefused, Profile: profile, Status: failure.status, Count: spans})
		t.mu.Unlock()
		forget(b.file)
	case time.Since(b.made) >= cfg.GetDuration(langfuseconfig.Retry):
		counts.Dropped += int64(spans)
		t.held -= spans
		t.happened = append(t.happened, Happened{Kind: HappenedDropped, Profile: profile, Count: spans})
		t.mu.Unlock()
		forget(b.file)
	default:
		b.tries++
		wait := min(firstWait<<min(b.tries-1, 10), longestWait)
		if failure != nil && failure.after > 0 {
			wait = min(failure.after, longestWait)
		}
		b.next = now.Add(wait)
		t.batches[profile] = append([]*batch{b}, t.batches[profile]...)
		t.happened = append(t.happened, Happened{Kind: HappenedFailed, Profile: profile, Status: statusOf(failure)})
		t.mu.Unlock()
	}
	if counts.Failure != was {
		log.Warn().Str("profile", profile).Str("problem", err.Error()).Msg("Langfuse rejected or failed to accept traces")
	}
	return 0, err
}

// statusOf returns the HTTP status from failure, or 0 if nil.
func statusOf(failure *refusal) int {
	if failure == nil {
		return 0
	}
	return failure.status
}

// named reports whether any span in spans matches the hex span ID.
func named(spans []*tracepb.Span, id string) bool {
	return slices.ContainsFunc(spans, func(span *tracepb.Span) bool { return hex.EncodeToString(span.GetSpanId()) == id })
}

// deliver posts an OTLP trace export request and returns rejected span count or a refusal error.
func deliver(ctx context.Context, cfg *config.Config, target Target, spans []*tracepb.Span) (int64, error) {
	body, err := proto.Marshal(request(target, spans))
	if err != nil {
		return 0, &refusal{status: http.StatusBadRequest, said: "Failed to encode traces: " + err.Error() + "."}
	}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, target.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, &refusal{status: http.StatusBadRequest, said: "Invalid Langfuse address: " + target.Shown + "."}
	}
	headers(post, target)
	post.Header.Set("Content-Type", "application/x-protobuf")
	post.Header.Set("x-langfuse-ingestion-version", ingestionVersion)
	response, err := client(cfg, max(cfg.GetDuration(langfuseconfig.Timeout), time.Second)).Do(post)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, &refusal{said: "Langfuse at " + target.Shown + " timed out."}
		}
		return 0, &refusal{said: "Langfuse at " + target.Shown + " is unreachable: " + strings.TrimSuffix(httpx.Unaddressed(err).Error(), ".") + "."}
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, answerRead))
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		answer := &colltrace.ExportTraceServiceResponse{}
		if strings.Contains(response.Header.Get("Content-Type"), "json") {
			protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(data, answer)
		} else {
			proto.Unmarshal(data, answer)
		}
		return answer.GetPartialSuccess().GetRejectedSpans(), nil
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return 0, &refusal{status: response.StatusCode, said: "Langfuse at " + target.Shown + " rejected project keys (" +
			response.Status + "). Check both keys in Langfuse settings."}
	}
	after, _ := httpx.RetryAfter(response.Header.Get("Retry-After"))
	return 0, &refusal{status: response.StatusCode, said: "Langfuse at " + target.Shown + " returned " + answered(response, data) + ".", after: after}
}

// spoolFolder returns the on-disk directory for unsent trace batches.
func spoolFolder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "langfuse", "spool")
}

// spooled returns persisted batch files for cfg ordered oldest first.
func spooled(cfg *config.Config) []string {
	entries, err := os.ReadDir(spoolFolder(cfg))
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), spanExt) {
			out = append(out, filepath.Join(spoolFolder(cfg), entry.Name()))
		}
	}
	slices.Sort(out)
	return out
}

// forget removes a spooled batch file and its media sidecar.
func forget(file string) {
	if file == "" {
		return
	}
	os.Remove(file)
	os.Remove(strings.TrimSuffix(file, spanExt) + mediaExt)
}

// spool writes unsent batches to disk with 0600 permissions and enforces the 64 MiB cap.
func (t *Traces) spool() {
	t.mu.Lock()
	left := t.batches
	t.batches = map[string][]*batch{}
	t.held = 0
	t.mu.Unlock()
	for profile, batches := range left {
		// The profile's retrying batches left memory, whether they reach the disk or are dropped while export is off.
		t.moved(profile)
		cfg := t.config.In(profile)
		target := Of(cfg)
		if !target.On {
			continue
		}
		for _, b := range batches {
			if b.file != "" {
				continue
			}
			body, err := proto.Marshal(request(target, b.spans))
			if err != nil {
				continue
			}
			mark := make([]byte, 4)
			rand.Read(mark)
			base := filepath.Join(spoolFolder(cfg), strconv.FormatInt(b.made.UnixNano(), 10)+"-"+hex.EncodeToString(mark))
			if err := fsx.Write(base+spanExt, body, 0o600); err != nil {
				log.Warn().Str("profile", profile).Err(err).Msg("Failed to spool unsent Langfuse traces to disk")
				continue
			}
			if len(b.uploads) > 0 {
				if media, err := json.Marshal(b.uploads); err == nil {
					fsx.Write(base+mediaExt, media, 0o600)
				}
			}
		}
		trim(cfg)
	}
}

// trim deletes oldest spooled batches until total disk usage is within 64 MiB.
func trim(cfg *config.Config) {
	files := spooled(cfg)
	sizes := make([]int64, len(files))
	var total int64
	for i, file := range files {
		for _, part := range []string{file, strings.TrimSuffix(file, spanExt) + mediaExt} {
			if info, err := os.Stat(part); err == nil {
				sizes[i] += info.Size()
			}
		}
		total += sizes[i]
	}
	for i := 0; total > spoolMost && i < len(files); i++ {
		forget(files[i])
		total -= sizes[i]
	}
}

// restore reloads unexpired spooled batches from disk at startup for enabled profiles.
func (t *Traces) restore() {
	names, err := profile.Names(t.config)
	if err != nil {
		return
	}
	// Restored batches move from the spool count to the retrying count, and expired or broken ones leave the spool.
	var restored []string
	defer func() {
		for _, name := range restored {
			t.moved(name)
		}
	}()
	for _, name := range names {
		cfg := t.config.In(name)
		if !Of(cfg).On {
			continue
		}
		files := spooled(cfg)
		if len(files) > 0 {
			restored = append(restored, name)
		}
		for _, file := range files {
			info, err := os.Stat(file)
			if err != nil || time.Since(info.ModTime()) > spoolAge {
				forget(file)
				continue
			}
			data, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			kept := &colltrace.ExportTraceServiceRequest{}
			if proto.Unmarshal(data, kept) != nil {
				forget(file)
				continue
			}
			b := &batch{made: time.Now(), file: file}
			for _, resource := range kept.GetResourceSpans() {
				for _, scope := range resource.GetScopeSpans() {
					b.spans = append(b.spans, scope.GetSpans()...)
				}
			}
			if media, err := os.ReadFile(strings.TrimSuffix(file, spanExt) + mediaExt); err == nil {
				json.Unmarshal(media, &b.uploads)
			}
			if len(b.spans) == 0 {
				forget(file)
				continue
			}
			t.mu.Lock()
			t.batches[name] = append(t.batches[name], b)
			t.held += len(b.spans)
			t.mu.Unlock()
		}
	}
}

// Reach tests Langfuse endpoint connectivity and authentication using an empty OTLP request.
func (t *Traces) Reach(ctx context.Context, cfg *config.Config) (time.Duration, error) {
	target := Of(cfg)
	if len(target.Problems) > 0 {
		return 0, errors.New(target.Problems[0])
	}
	began := time.Now()
	_, err := deliver(ctx, cfg, target, nil)
	return time.Since(began), err
}

// Test exports a synthetic connection-test trace to verify end-to-end ingestion.
func (t *Traces) Test(ctx context.Context, cfg *config.Config) (time.Duration, error) {
	target := Of(cfg)
	if len(target.Problems) > 0 {
		return 0, errors.New(target.Problems[0])
	}
	if target.Public == "" || target.Secret == "" {
		return 0, errors.New("Both Langfuse project keys are required. Configure them in Langfuse settings.")
	}
	profile := cfg.Profile()
	tr := trace{id: traceID("test::" + profile + "::" + strconv.FormatInt(time.Now().UnixNano(), 10)), name: "icebath connection test",
		tags: []string{"icebath", "langfuse", "test"}, metadata: map[string]string{"profile": profile}, sampled: true}
	o := &observation{profile: profile, trace: &tr, id: spanID(), parent: spanID(), name: tr.name, kind: "span", start: time.Now(), end: time.Now(),
		root: true, metadata: map[string]any{"test": true}}
	c := &capturer{mode: target.Capture, chars: target.Chars, depth: target.Depth, profile: profile}
	began := time.Now()
	_, err := deliver(ctx, cfg, target, []*tracepb.Span{c.spanOf(o, tr, target)})
	took := time.Since(began)
	t.mu.Lock()
	counts := t.countsOf(profile)
	counts.Tried = time.Now()
	if err == nil {
		counts.Last, counts.Failure, counts.Keys = counts.Tried, "", false
	} else {
		failure, _ := errors.AsType[*refusal](err)
		counts.Failure, counts.Keys = err.Error(), failure != nil && (failure.status == http.StatusUnauthorized || failure.status == http.StatusForbidden)
	}
	t.mu.Unlock()
	t.moved(profile)
	return took, err
}
