package logs

import (
	"os"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// Layout of the time a line of a feature's log starts with
const Stamp = "2006-01-02 15:04:05"

// A log file a feature keeps at the path, written as every log of icebath is: turned over at the size the settings give with as many kept,
// owner-only, several processes writing it safely, its folder made when missing and the one above it never. Each line written to it is
// the feature's to mask with redact.Logged
func File(cfg *config.Config, path string) *logx.File {
	return logx.NewFile(path, int64(cfg.GetInt(logsconfig.MaxSize)), cfg.GetInt(logsconfig.Backups))
}

// What a program a feature runs writes to its standard output or error, into the log file the feature keeps at the path: each whole line
// masked as every log line is and, when stamped, led by the time it came. Close writes what is left and closes the file
func Lines(cfg *config.Config, path string, stamped bool) *logx.LineWriter {
	return Masking(File(cfg, path), stamped)
}

// What one program writes, into a log file several programs write: each whole line masked as every log line is and, when stamped, led by
// the time it came, so the lines of the programs never mix. Each line is a record of its own and stays one line: every control character
// in it, and every character a log reader takes as a line break, is a space, so what a program prints can never start a record of its
// own past the one its line is. Flush writes what is left. Close closes the file too
func Masking(file *logx.File, stamped bool) *logx.LineWriter {
	return logx.Lines(file, func(line string) string {
		line = redact.LogLine(redact.Logged(line))
		if stamped {
			line = time.Now().Format(Stamp) + " " + line
		}
		return line
	})
}

// The file a program a feature starts writes its output to when the program outlives icebath, so no process of icebath can carry its lines:
// what the one before wrote turned over first, as many kept as the settings give, made as log files are. Name it in the feature's
// status.Logger, and the logs keep it within the size the settings give as it grows
func Capture(cfg *config.Config, path string) (*os.File, error) {
	return logx.Capture(path, cfg.GetInt(logsconfig.Backups))
}

// Writes a whole report to a file of its own, masked as every log is, such as the output of a failed step. The report is one record that
// keeps its lines: every control character in it but the line break is a space, and no line after the first can start a record, as every
// time in such a line is broken and one that starts as JSON gets a space before it, so a reader of the log reads the report whole whatever
// it quotes
func Note(path, text string) error {
	return logx.Note(path, []byte(redact.Logged(text)))
}

// Values the profile of the settings keeps as secrets, which a text that leaves this computer has masked. None before main.go handed the
// way to them over
func (l *Logs) Known(cfg *config.Config) []string {
	l.mu.Lock()
	known := l.known
	l.mu.Unlock()
	if known == nil {
		return nil
	}
	return known(cfg)
}
