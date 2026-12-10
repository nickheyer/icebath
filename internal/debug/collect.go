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

	"github.com/nickheyer/icebath/v2/internal/config"
	debugconfig "github.com/nickheyer/icebath/v2/internal/debug/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// keptFor is how long a collected bundle remains available to Share.
const keptFor = 15 * time.Minute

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
}

// Collect builds a redacted debug report and optional full-log attachments for cfg, caching the bundle by token.
func (d *Debug) Collect(ctx context.Context, cfg *config.Config, lines int, alone bool) Bundle {
	d.Sweep(ctx)
	if lines <= 0 {
		lines = d.config.GetInt(debugconfig.Lines)
	}
	whole := int64(d.config.GetInt(debugconfig.Whole))
	secrets := status.Secrets(cfg)
	now := time.Now()
	var report strings.Builder
	fmt.Fprintf(&report, "icebath debug report, generated %s, profile %s\n\n", now.Format(time.RFC3339), cfg.Profile())
	report.WriteString(d.status.Dump(ctx, cfg, false))
	var parts []Part
	for _, log := range d.status.Logs(cfg) {
		count := log.Lines
		if count <= 0 {
			count = lines
		}
		end, err := tail(log.Path, whole)
		// Format structured icebath logs as readable lines; leave other logs raw.
		end = logs.Readable(end)
		fmt.Fprintf(&report, "\n--- %s (%s, last %s) ---\n", log.Title, filepath.Base(log.Path), strs.Count(count, "line"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			report.WriteString("(not written yet)\n")
			continue
		case err != nil:
			report.WriteString("(could not be read: " + err.Error() + ")\n")
			continue
		case len(end) == 0:
			report.WriteString("(empty)\n")
			continue
		}
		report.WriteString(last(end, count))
		if log.Whole && !alone {
			parts = append(parts, Part{Title: log.Title, Text: fmt.Sprintf("icebath log %s for profile %s, generated %s, last %s\n\n%s",
				filepath.Base(log.Path), cfg.Profile(), now.Format(time.RFC3339), strs.Size(float64(len(end))), end)})
		}
	}
	bundle := Bundle{Token: strs.Token(24), Made: now, Profile: cfg.Profile(),
		Parts: append([]Part{{Title: "Report", Text: report.String()}}, parts...)}
	for i := range bundle.Parts {
		bundle.Parts[i].Text = redact.Shared(bundle.Parts[i].Text, secrets...)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for token, kept := range d.bundles {
		if time.Since(kept.Made) > keptFor {
			delete(d.bundles, token)
		}
	}
	d.bundles[bundle.Token] = bundle
	return bundle
}

// tail reads up to most trailing bytes from path starting on a line boundary, returning valid UTF-8.
func tail(path string, most int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start := max(info.Size()-most, 0)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, most))
	if err != nil {
		return "", err
	}
	if start > 0 {
		// Drop the partial leading line when seeking into the middle of the file.
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil
		}
	}
	return strings.ToValidUTF8(string(data), "�"), nil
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

// take retrieves and deletes a collected bundle by token, returning false if missing or expired.
func (d *Debug) take(token string) (Bundle, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	bundle, ok := d.bundles[token]
	delete(d.bundles, token)
	if !ok || time.Since(bundle.Made) > keptFor {
		return Bundle{}, false
	}
	return bundle, true
}
