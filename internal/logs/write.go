package logs

import (
	"os"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	logsconfig "github.com/lotekrelay/icebath/v2/internal/logs/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

// Stamp is the timestamp layout prefixing feature log lines.
const Stamp = "2006-01-02 15:04:05"

// File opens a feature-owned rotating log file at path using configured size and backup retention limits.
func File(cfg *config.Config, path string) *logx.File {
	return logx.NewFile(path, int64(cfg.GetInt(logsconfig.MaxSize)), cfg.GetInt(logsconfig.Backups))
}

// Lines wraps File in a line-buffered writer that masks secrets and optionally prepends timestamps.
func Lines(cfg *config.Config, path string, stamped bool) *logx.LineWriter {
	return Masking(File(cfg, path), stamped)
}

// Masking wraps file in a single-line writer that redacts secrets, sanitizes control characters, and optionally prepends timestamps.
func Masking(file *logx.File, stamped bool) *logx.LineWriter {
	return logx.Lines(file, func(line string) string {
		line = redact.LogLine(redact.Logged(line))
		if stamped {
			line = time.Now().Format(Stamp) + " " + line
		}
		return line
	})
}

// Capture rotates any previous log at path and opens a fresh file for child processes that outlive icebath.
func Capture(cfg *config.Config, path string) (*os.File, error) {
	return logx.Capture(path, cfg.GetInt(logsconfig.Backups))
}

// Note writes a masked multi-line report safely as one log record at path.
func Note(path, text string) error {
	return logx.Note(path, []byte(redact.Logged(text)))
}

// Known returns known secret values for the profile in cfg, or nil before Knowing is wired.
func (l *Logs) Known(cfg *config.Config) []string {
	l.mu.Lock()
	known := l.known
	l.mu.Unlock()
	if known == nil {
		return nil
	}
	return known(cfg)
}
