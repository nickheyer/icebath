package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// planFile plans saving a preserved file in the import directory with secrets redacted.
func (m *Migrate) planFile(_ context.Context, cfg *config.Config, thing Thing) Fit {
	file, _ := thing.Value.(File)
	if !filepath.IsLocal(filepath.FromSlash(file.Name)) {
		return Fit{State: Refused, Why: "The filename escapes the import directory."}
	}
	return Fit{State: Fresh, Does: "Saves " + file.Name + " for review", To: filepath.Join(importsFolder(cfg), "<import id>", file.Name)}
}

// landFile writes a preserved file into the import directory with 0600 permissions and secrets redacted.
func (m *Migrate) landFile(ctx context.Context, _ *config.Config, thing Thing, _ Settle) (Landed, error) {
	file, _ := thing.Value.(File)
	folder := folderIn(ctx)
	if folder == "" {
		return Landed{}, errors.New("Saving a preserved file requires an active import directory.")
	}
	path := filepath.Join(folder, filepath.FromSlash(file.Name))
	if !fsx.Inside(path, folder) {
		return Landed{}, fmt.Errorf("%s escapes the import directory.", file.Name)
	}
	data := Masked(file.Name, file.Data)
	if err := fsx.Write(path, data, 0o600); err != nil {
		return Landed{}, err
	}
	return Landed{Did: Added, Name: path, Digest: Digest(data), Said: "Saved to " + filepath.Clean(path) + "."}, nil
}

// Removes a saved file unless its contents have changed since import.
func (m *Migrate) undoFile(_ context.Context, _ *config.Config, landed Landed, _ Earlier) (string, error) {
	data, err := os.ReadFile(landed.Name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "Already removed.", nil
	case err != nil:
		return "", err
	case Digest(data) != landed.Digest:
		return "Modified since import; kept at " + filepath.Clean(landed.Name) + ".", nil
	}
	if err := os.Remove(landed.Name); err != nil {
		return "", err
	}
	// Remove empty subdirectories inside the import directory.
	for dir := filepath.Dir(landed.Name); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil || filepath.Base(filepath.Dir(dir)) == "migrate" {
			break
		}
	}
	return "Removed " + filepath.Clean(landed.Name) + ".", nil
}

// Matches identifier words split by underscores, dashes, dots, or camelCase boundaries.
var nameWords = lazyRegexp(`[A-Z]?[a-z0-9]+|[A-Z]+(?:[^a-z]|$)`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// SecretKey reports whether a field or variable name indicates a secret (for example OPENAI_API_KEY, apiKey, or bot-token).
func SecretKey(name string) bool {
	var words []string
	for _, word := range nameWords().FindAllString(strings.NewReplacer("-", "_", ".", "_").Replace(name), -1) {
		words = append(words, strings.Trim(word, "_"))
	}
	joined := strings.ToUpper(strings.Join(words, "_"))
	return redact.SecretName(joined) || strings.Contains(joined, "PASSWORD") || strings.HasSuffix(joined, "APIKEY")
}

// Placeholder used to redact secret values in saved files.
const mask = "[masked]"

// Masked redacts secret fields and token-like values in JSON or plain text files.
func Masked(name string, data []byte) []byte {
	if strings.HasSuffix(strings.ToLower(name), ".json") {
		var value any
		if json.Unmarshal(data, &value) == nil {
			if out, err := json.MarshalIndent(masking(value, false), "", "  "); err == nil {
				return append(out, '\n')
			}
		}
	}
	return []byte(redact.File(string(data), true))
}

// Recursively redacts secret values in decoded JSON structures; secret indicates a secret-named parent key.
func masking(value any, secret bool) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, inner := range v {
			out[key] = masking(inner, SecretKey(key))
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, inner := range v {
			out[i] = masking(inner, secret)
		}
		return out
	case string:
		if secret && redact.SecretValue(v) || redact.Holds(v) {
			return mask
		}
	}
	return value
}
