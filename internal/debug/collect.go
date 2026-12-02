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

// How long a collected report is kept for the share that uploads it
const keptFor = 15 * time.Minute

// One text of a debug report, as it is uploaded
type Part struct {
	Title string
	Text  string
}

// A debug report as it will leave this computer: the report itself first, then each log shared whole, every secret in them masked
type Bundle struct {
	// What a share names the report by, kept for a while after it was made
	Token string
	Parts []Part
	Made  time.Time
	// Profile it is of
	Profile string
}

// Collects the debug report of the profile of the settings, kept by its token for the share that uploads it exactly as the person read it:
// when and of what it is, the setup summary, the end of each log a feature keeps, lines of each as the log or the lines given say, the
// settings' count for none; and, unless the report alone is asked for, each log a feature shares whole, as much of its end as the settings
// say. Every part has every secret in it masked, the profile's own wherever they stand
func (d *Debug) Collect(ctx context.Context, cfg *config.Config, lines int, alone bool) Bundle {
	d.Sweep(ctx)
	if lines <= 0 {
		lines = d.config.GetInt(debugconfig.Lines)
	}
	whole := int64(d.config.GetInt(debugconfig.Whole))
	secrets := status.Secrets(cfg)
	now := time.Now()
	var report strings.Builder
	fmt.Fprintf(&report, "icebath debug report, made %s, of the profile %s\n\n", now.Format(time.RFC3339), cfg.Profile())
	report.WriteString(d.status.Dump(ctx, cfg, false))
	var parts []Part
	for _, log := range d.status.Logs(cfg) {
		count := log.Lines
		if count <= 0 {
			count = lines
		}
		end, err := tail(log.Path, whole)
		// The records of icebath's own logs read as lines a person reads, every other line as it is
		end = logs.Readable(end)
		fmt.Fprintf(&report, "\n--- %s, %s, last %s ---\n", log.Title, filepath.Base(log.Path), strs.Count(count, "line"))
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
			parts = append(parts, Part{Title: log.Title, Text: fmt.Sprintf("icebath log %s of the profile %s, made %s, its last %s\n\n%s",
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

// The end of the file, at most so many bytes of it and from the start of a line, its text made valid UTF-8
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
		// The first line is cut where the read began, so it is left out
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil
		}
	}
	return strings.ToValidUTF8(string(data), "�"), nil
}

// The last lines of a text, as many as given, each ending in a line break
func last(text string, count int) string {
	text = strings.TrimRight(text, "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	return strings.Join(lines, "\n") + "\n"
}

// The report collected under the token, taken out so it is shared once; false when none is kept, as one older than a while is not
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
