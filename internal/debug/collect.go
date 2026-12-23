package debug

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	debugconfig "github.com/lotekrelay/icebath/v2/internal/debug/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// keptFor is how long a collected bundle remains available to Share.
const keptFor = 15 * time.Minute

// maskedBanner heads every part of the full report so a reader of the paste knows secrets were masked before upload.
const maskedBanner = "[icebath debug report: keys, tokens and passwords were masked before upload.]\n"

// Part is one section of a debug report prepared for upload.
type Part struct {
	Title string
	Text  string
}

// Bundle holds a collected, redacted debug report and its full-log attachments.
type Bundle struct {
	// Token identifying the collected bundle for a subsequent Share call.
	Token string
	Parts []Part
	Made  time.Time
	// Target profile name for the report.
	Profile string
	// Full is set for the masked report with logs, and clear for the allowlisted public summary.
	Full bool
	// sharing is set while a Share uploads the bundle, so a second Share of the same token uploads nothing.
	sharing bool
}

// SharedLogs reports whether a report collected for ctx may hold the shared logs, crash reports and update log outside the profile
// folder, which hold the records of every profile: for every caller but a connection held to one profile (server.Scoped), as
// LogsService decides. A command from a chat reaches them for no caller, as /logs reads only the profile's logs there.
func SharedLogs(ctx context.Context) bool {
	_, scoped := server.Scoped(ctx)
	return !scoped
}

// Collect builds a redacted debug report and optional full-log attachments for cfg, caching the bundle by token. It makes no network
// call, so a report viewed on this computer never touches a paste service. Each log is read once and masked whole before the report
// tail and the attachment are cut from it, so a cut never separates a secret from the name that marks it. Unless shared is set
// (SharedLogs), the report holds only the logs inside the profile's folder.
func (d *Debug) Collect(ctx context.Context, cfg *config.Config, lines int, alone, shared bool) Bundle {
	if lines <= 0 {
		lines = d.config.GetInt(debugconfig.Lines)
	}
	lines = min(lines, debugconfig.LinesMost)
	whole := int64(d.config.GetInt(debugconfig.Whole))
	secrets := known(cfg)
	now := time.Now()
	var report strings.Builder
	report.WriteString(maskedBanner)
	fmt.Fprintf(&report, "icebath debug report, generated %s, profile %s\n\n", now.Format(time.RFC3339), cfg.Profile())
	dump := redact.Shared(d.status.Dump(ctx, cfg, false), secrets...)
	report.WriteString(dump)
	// A caller without the shared logs gets the logs inside the profile's folder alone: the shared logs, crash reports and update log
	// hold the records of every profile, as LogsService and /logs withhold them from it too.
	mine := cfg.ProfileDir(cfg.Profile())
	var parts []Part
	for _, log := range d.status.Logs(cfg) {
		if ctx.Err() != nil {
			break
		}
		if !shared && !fsx.Inside(log.Path, mine) {
			continue
		}
		count := lines
		if log.Lines > 0 {
			count = min(log.Lines, lines)
		}
		snap, err := capture(log.Path, whole, count)
		name := filepath.Base(snap.path)
		fmt.Fprintf(&report, "\n--- %s (%s, last %s) ---\n", log.Title, name, strs.Count(count, "line"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			report.WriteString("(not written yet)\n")
			continue
		case err != nil:
			report.WriteString("(could not be read: " + redact.Shared(err.Error(), secrets...) + ")\n")
			continue
		case snap.text == "":
			report.WriteString("(empty)\n")
			continue
		}
		masked := redact.Shared(logs.Readable(snap.text), secrets...)
		report.WriteString(last(masked, count))
		if !log.Whole || alone {
			continue
		}
		end, capped := keepLast(masked, whole)
		if snap.cut || capped {
			end = "[... cut, showing the last " + strs.Size(float64(len(end))) + " ...]\n" + end
		}
		// Each full log carries the setup dump so it reads on its own when shared apart from the report.
		parts = append(parts, Part{Title: log.Title, Text: fmt.Sprintf("%sicebath log %s for profile %s, generated %s, last %s\n\n%s"+
			"\n--- full %s ---\n%s", maskedBanner, name, cfg.Profile(), now.Format(time.RFC3339), strs.Size(float64(len(end))), dump, name,
			end)})
	}
	bundle := Bundle{Token: strs.Token(24), Made: now, Profile: cfg.Profile(), Full: true,
		Parts: append([]Part{{Title: "Report", Text: report.String()}}, parts...)}
	d.keep(bundle)
	return bundle
}

// known returns every secret value the full report is scrubbed of: settings marked secret, keys file values, provider headers, and the
// keys, sign-in tokens and headers this process obtained at run time for the profile.
func known(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	return append(status.Secrets(cfg), redact.GotOf(cfg.Profile())...)
}

// keep stores bundle under its token for a later Share and forgets bundles older than keptFor.
func (d *Debug) keep(bundle Bundle) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for token, kept := range d.bundles {
		if time.Since(kept.Made) > keptFor {
			delete(d.bundles, token)
		}
	}
	d.bundles[bundle.Token] = bundle
}

// snapshot is one read of a log, from which the report tail and the full attachment are both cut, so a rotation between two reads
// never makes the report look newer than the attachment.
type snapshot struct {
	// File read: the log, or its newest rotated copy when the log is missing or empty
	path string
	// Valid UTF-8 text from the end of the file, starting on a line boundary
	text string
	// Whether earlier lines of the file were left out
	cut bool
}

// capture reads the end of the log at path, or of its newest rotated copy when the log is missing or empty. It reads most bytes, and up
// to twice that while fewer than lines+1 line breaks arrived, so the line tail fills even when lines are long. An empty log with no
// rotated copy gives an empty snapshot, and a missing one an error wrapping fs.ErrNotExist.
func capture(path string, most int64, lines int) (snapshot, error) {
	at, size := path, int64(0)
	for _, candidate := range []string{path, path + ".1"} {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			at, size = candidate, info.Size()
			break
		}
	}
	if size == 0 {
		if _, err := os.Stat(path); err != nil {
			return snapshot{path: path}, err
		}
		return snapshot{path: path}, nil
	}
	f, err := logx.Open(at)
	if err != nil {
		return snapshot{path: at}, err
	}
	defer f.Close()
	start := max(size-most, 0)
	data, err := io.ReadAll(io.NewSectionReader(f, start, size-start))
	if err != nil {
		return snapshot{path: at}, err
	}
	if start > 0 && bytes.Count(data, []byte{'\n'}) <= lines+1 {
		wider := max(size-2*most, 0)
		more, err := io.ReadAll(io.NewSectionReader(f, wider, start-wider))
		if err != nil {
			return snapshot{path: at}, err
		}
		data, start = append(more, data...), wider
	}
	if start > 0 {
		// Keep the first line only when the read began right after a line break.
		before := make([]byte, 1)
		if _, err := f.ReadAt(before, start-1); err != nil || before[0] != '\n' {
			if i := bytes.IndexByte(data, '\n'); i >= 0 {
				data = data[i+1:]
			} else {
				data = nil
			}
		}
	}
	return snapshot{path: at, text: strings.ToValidUTF8(string(data), "�"), cut: start > 0}, nil
}

// keepLast returns at most the last most bytes of text without a partial first line, and whether anything was left out.
func keepLast(text string, most int64) (string, bool) {
	if int64(len(text)) <= most {
		return text, false
	}
	cut := len(text) - int(most)
	if text[cut-1] == '\n' {
		return text[cut:], true
	}
	if i := strings.IndexByte(text[cut:], '\n'); i >= 0 {
		return text[cut+i+1:], true
	}
	return "", true
}

// last returns the final count lines of text with a trailing newline.
func last(text string, count int) string {
	text = strings.TrimRight(text, "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	return strings.Join(lines, "\n") + "\n"
}

// ErrExpired is returned by Share when a report token has expired or was already shared.
var ErrExpired = errors.New("That report expired. Reports are kept for 15 minutes. Generate a new one, then share it.")

// ErrSharing is returned by Share when another upload for the same token is already in progress.
var ErrSharing = errors.New("That report is being uploaded already.")

// claim reserves the collected bundle for token for a single upload after pruning expired bundles.
// Returns ErrExpired if missing and ErrSharing if an upload is already running so reports are never uploaded twice.
// The bundle remains reserved until the upload finishes (even if it expires mid-upload): release restores it on
// failure, and drop removes it on success.
func (d *Debug) claim(token string) (Bundle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for key, kept := range d.bundles {
		if now.Sub(kept.Made) > keptFor && !kept.sharing {
			delete(d.bundles, key)
		}
	}
	bundle, ok := d.bundles[token]
	switch {
	case !ok:
		return Bundle{}, ErrExpired
	case bundle.sharing:
		return Bundle{}, ErrSharing
	}
	bundle.sharing = true
	d.bundles[token] = bundle
	return bundle, nil
}

// release gives back a bundle claim took, after an upload that failed, so the share can be tried again.
func (d *Debug) release(token string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if bundle, ok := d.bundles[token]; ok {
		bundle.sharing = false
		d.bundles[token] = bundle
	}
}

// drop removes a collected bundle token after a successful upload.
func (d *Debug) drop(token string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.bundles, token)
}
