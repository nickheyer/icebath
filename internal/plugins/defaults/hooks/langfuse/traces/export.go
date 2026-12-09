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

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the service, which a user controls it by
const Name = "langfuse"

// How often the service looks at what is due, and the longest its stop gives the last sends
const (
	look     = time.Second
	lastSend = 10 * time.Second
)

// Wait after a batch Langfuse did not take before it is tried again, twice as long each time up to the longest
const (
	firstWait   = time.Second
	longestWait = time.Minute
)

// Batches kept on disk for the next start: most bytes of them for a profile, the oldest dropped past it, and how old one may grow
const (
	spoolMost = 64 << 20
	spoolAge  = 7 * 24 * time.Hour
)

// Ends of the files of a batch kept on disk: its spans as an OTLP request, and the media they name
const (
	spanExt  = ".otlp"
	mediaExt = ".media"
)

// One batch of a profile's observations as spans, ready to go, with the media they name and how sending it went so far
type batch struct {
	spans   []*tracepb.Span
	uploads []upload
	// When it was written, how often it was tried, when it may be tried next, and the file it was kept in on disk, empty for none
	made  time.Time
	tries int
	next  time.Time
	file  string
}

func (t *Traces) Sources() []runner.Source {
	return nil
}

// The traces as a service of this icebath: it stops after the runs did, so what their turns ended with goes out too
func (t *Traces) Service() runner.Service {
	return runner.Service{Name: Name, Title: "Langfuse", About: "Sends the traces of sessions to the Langfuse projects of the profiles that turned it on",
		Limit: lastSend + 5*time.Second, Last: true}
}

// Sends what is due every second, and a batch as soon as one is full, until the context ends: then everything still open ends, what waits
// is sent once more within ten seconds and what Langfuse did not take is kept on disk for the next start. Batches kept by the last stop
// are taken up first
func (t *Traces) Start(ctx context.Context, _ *runner.Runner) error {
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

// Sends what is due of every profile with something waiting, or all of it when now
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

// Sends what waits for the profile now, whether it is due or not: how many observations Langfuse took, and why the last try failed
func (t *Traces) Send(ctx context.Context, profile string) (int, error) {
	return t.send(ctx, profile, true)
}

// Sends what is due of the profile: the observations that waited long enough or fill a batch written into batches, then each batch whose
// wait passed, oldest first, or everything when now. A profile that no longer sends drops what waits for it. How many observations
// Langfuse took, and why the last try failed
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
			// Langfuse can't be reached, so the batches after this one wait for the next try untried
			t.requeue(profile, due[i+1:])
			break
		}
	}
	if sent > 0 {
		say(target, profile, "Langfuse took "+strs.Count(sent, "observation"))
	}
	return sent, last
}

// Writes the observations of the profile that are due into batches: all of them when now or when they fill a batch, otherwise once the
// oldest waited as long as the profile says. Their content is made ready to leave here, off the turns that made them
func (t *Traces) write(cfg *config.Config, target Target, profile string, now bool) {
	size := max(cfg.GetInt(langfuseconfig.Batch), 1)
	t.mu.Lock()
	waiting := t.waiting[profile]
	if len(waiting) == 0 || !now && len(waiting) < size && time.Since(waiting[0].end) < cfg.GetDuration(langfuseconfig.Interval) {
		t.mu.Unlock()
		return
	}
	delete(t.waiting, profile)
	// What the trace says of itself as each observation was taken, so what a hook sets on it later is not read while it changes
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
}

// The batches of the profile whose wait passed, or all of them when now, taken out to be tried. Those tried for longer than the profile
// lets are dropped, and so said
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
	return out
}

// Puts batches that were not tried back among the profile's, after the one a failed try just put first, so the oldest go first again
func (t *Traces) requeue(profile string, batches []*batch) {
	if len(batches) == 0 {
		return
	}
	t.mu.Lock()
	t.batches[profile] = slices.Insert(t.batches[profile], min(1, len(t.batches[profile])), batches...)
	t.mu.Unlock()
}

// Drops everything that waits for a profile that no longer sends, the batches it kept on disk with it: nothing leaves once sending is off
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
	for _, file := range spooled(t.config.In(profile)) {
		forget(file)
	}
}

// Sends one batch and notes how it went: taken, the spans Langfuse refused counted. The keys refused, or the batch refused, dropped. One
// too large split in two and tried again. One a later try may take put back to wait twice as long as before, unless it was tried for as
// long as the profile lets. Its media go up once Langfuse took it. How many observations Langfuse took
func (t *Traces) post(ctx context.Context, cfg *config.Config, target Target, profile string, b *batch) (int, error) {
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
					log.Warn().Str("profile", profile).Str("problem", uploaded.Error()).Msg("An image of a trace did not go up to Langfuse")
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
		// The media go with the spans that name them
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
		log.Warn().Str("profile", profile).Str("problem", err.Error()).Msg("Langfuse did not take the traces sent")
	}
	return 0, err
}

// Status a refusal answered, zero when nothing answered
func statusOf(failure *refusal) int {
	if failure == nil {
		return 0
	}
	return failure.status
}

// Whether one of the spans is the observation of the id, as hex
func named(spans []*tracepb.Span, id string) bool {
	return slices.ContainsFunc(spans, func(span *tracepb.Span) bool { return hex.EncodeToString(span.GetSpanId()) == id })
}

// Posts the spans to Langfuse's ingestion of traces once, within the time a request has: how many spans it said it refused, or why it took
// none of them
func deliver(ctx context.Context, cfg *config.Config, target Target, spans []*tracepb.Span) (int64, error) {
	body, err := proto.Marshal(request(target, spans))
	if err != nil {
		return 0, &refusal{status: http.StatusBadRequest, said: "The traces could not be written: " + err.Error() + "."}
	}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, target.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, &refusal{status: http.StatusBadRequest, said: "The address of Langfuse, " + target.Shown + ", is not one a request can go to."}
	}
	headers(post, target)
	post.Header.Set("Content-Type", "application/x-protobuf")
	post.Header.Set("x-langfuse-ingestion-version", ingestionVersion)
	response, err := client(cfg, max(cfg.GetDuration(langfuseconfig.Timeout), time.Second)).Do(post)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, &refusal{said: "Langfuse at " + target.Shown + " did not answer in time."}
		}
		return 0, &refusal{said: "Langfuse at " + target.Shown + " can't be reached: " + strings.TrimSuffix(httpx.Unaddressed(err).Error(), ".") + "."}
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
		return 0, &refusal{status: response.StatusCode, said: "Langfuse at " + target.Shown + " refused the keys of the project (" +
			response.Status + "). Check both keys under Langfuse in the settings."}
	}
	after, _ := httpx.RetryAfter(response.Header.Get("Retry-After"))
	return 0, &refusal{status: response.StatusCode, said: "Langfuse at " + target.Shown + " answered " + answered(response, data) + ".", after: after}
}

// Folder of the profile where batches Langfuse did not take by the last stop wait for the next start
func spoolFolder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "langfuse", "spool")
}

// Files of the batches the profile keeps on disk, oldest first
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

// Removes the files a batch was kept in, nothing for one never kept
func forget(file string) {
	if file == "" {
		return
	}
	os.Remove(file)
	os.Remove(strings.TrimSuffix(file, spanExt) + mediaExt)
}

// Keeps on disk what Langfuse did not take by the end of the stop, each batch as the request it would be, owner-only, the oldest of a
// profile dropped once they come to more than 64 MiB
func (t *Traces) spool() {
	t.mu.Lock()
	left := t.batches
	t.batches = map[string][]*batch{}
	t.held = 0
	t.mu.Unlock()
	for profile, batches := range left {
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
				log.Warn().Str("profile", profile).Err(err).Msg("Traces Langfuse did not take could not be kept for the next start")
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

// Drops the oldest batches the profile keeps on disk while they come to more than 64 MiB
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

// Takes up the batches the last stop kept on disk, for every profile that sends traces: each one younger than a week is tried again from
// now as if it were new, an older one dropped
func (t *Traces) restore() {
	names, err := profile.Names(t.config)
	if err != nil {
		return
	}
	for _, name := range names {
		cfg := t.config.In(name)
		if !Of(cfg).On {
			continue
		}
		for _, file := range spooled(cfg) {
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

// Asks the profile's Langfuse whether it takes what is sent with the keys, by a request that carries no span, so nothing shows in the
// project: how long it took, or why it does not
func (t *Traces) Reach(ctx context.Context, cfg *config.Config) (time.Duration, error) {
	target := Of(cfg)
	if len(target.Problems) > 0 {
		return 0, errors.New(target.Problems[0])
	}
	began := time.Now()
	_, err := deliver(ctx, cfg, target, nil)
	return time.Since(began), err
}

// Sends one trace of no content to the profile's Langfuse now, as a user asks to see that it takes what is sent: how long it took, or
// why it did not take it
func (t *Traces) Test(ctx context.Context, cfg *config.Config) (time.Duration, error) {
	target := Of(cfg)
	if len(target.Problems) > 0 {
		return 0, errors.New(target.Problems[0])
	}
	if target.Public == "" || target.Secret == "" {
		return 0, errors.New("Both keys of the Langfuse project are needed. Set them under Langfuse in the settings.")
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
	return took, err
}
