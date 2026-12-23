package hooks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	hooksconfig "github.com/lotekrelay/icebath/v2/internal/hooks/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Spill enforces the profile's hook output character limit by saving oversized text to a session file
// and returning a truncation marker with head and tail previews.
func Spill(cfg *config.Config, text, session, source string) string {
	if !cfg.GetBool(hooksconfig.SpillEnabled) {
		return text
	}
	limit := cfg.GetInt(hooksconfig.SpillMaxChars)
	total := utf8.RuneCountInString(text)
	if total <= limit {
		return text
	}
	head, tail := max(cast.ToInt(cfg.Get(hooksconfig.SpillPreviewHead)), 0), max(cast.ToInt(cfg.Get(hooksconfig.SpillPreviewTail)), 0)
	saved, err := spill(cfg, text, session)
	if err != nil {
		log.Warn().Msgf("hook output spill failed: %v", err)
	}
	first := fmt.Sprintf("[%s output of %s chars truncated. ", source, strs.Thousands(total))
	if saved != "" {
		first += "The full content is saved to " + saved + "]"
	} else {
		first += "The full content is unavailable, because it could not be saved]"
	}
	parts := []string{first}
	if head > 0 {
		parts = append(parts, "--- head ---", strs.Head(text, head))
	}
	if tail > 0 && total > head {
		parts = append(parts, "--- tail ---", strs.Tail(text, tail))
	}
	return strings.Join(parts, "\n")
}

// spill writes text to a new file inside a private, non-symlink session subdirectory.
func spill(cfg *config.Config, text, session string) (string, error) {
	base := cfg.GetPath(hooksconfig.SpillDirectory)
	segment := strings.NewReplacer("/", "_", `\`, "_", "..", "_").Replace(session)
	if segment == "" {
		segment = "no-session"
	}
	dir := filepath.Join(base, segment)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("spill dir is not a directory (symlink?): %s", dir)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", err
		}
	}
	path := filepath.Join(dir, strs.Random(16)+".txt")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if _, err := file.WriteString(text); err != nil {
		file.Close()
		os.Remove(path)
		return "", err
	}
	if err := file.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}
