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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// planFile returns how a kept file would be written: in the import's folder, with its secrets masked.
func (m *Migrate) planFile(_ context.Context, cfg *config.Config, thing Thing) Fit {
	file, _ := thing.Value.(File)
	if !filepath.IsLocal(filepath.FromSlash(file.Name)) {
		return Fit{State: Refused, Why: "Its name points outside the import folder."}
	}
	return Fit{State: Fresh, Does: "Keeps " + file.Name + " for you to look at", To: filepath.Join(importsFolder(cfg), "<import id>", file.Name)}
}

// landFile writes a kept file into the current import's folder, with its secrets masked and only its owner able to read it.
func (m *Migrate) landFile(ctx context.Context, _ *config.Config, thing Thing, _ Settle) (Landed, error) {
	file, _ := thing.Value.(File)
	folder := folderIn(ctx)
	if folder == "" {
		return Landed{}, errors.New("A kept file needs an import to keep it in.")
	}
	path := filepath.Join(folder, filepath.FromSlash(file.Name))
	if !fsx.Inside(path, folder) {
		return Landed{}, fmt.Errorf("%s points outside the import folder.", file.Name)
	}
	data := Masked(file.Name, file.Data)
	if err := fsx.Write(path, data, 0o600); err != nil {
		return Landed{}, err
	}
	return Landed{Did: Added, Name: path, Digest: Digest(data), Said: "Kept in " + filepath.Clean(path) + "."}, nil
}

// Removes a kept file, unless it changed since
func (m *Migrate) undoFile(_ context.Context, _ *config.Config, landed Landed, _ Earlier) (string, error) {
	data, err := os.ReadFile(landed.Name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "It was gone already.", nil
	case err != nil:
		return "", err
	case Digest(data) != landed.Digest:
		return "It changed since, so it stays at " + filepath.Clean(landed.Name) + ".", nil
	}
	if err := os.Remove(landed.Name); err != nil {
		return "", err
	}
	// Folders the file was in inside the import's folder go once they hold nothing
	for dir := filepath.Dir(landed.Name); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil || filepath.Base(filepath.Dir(dir)) == "migrate" {
			break
		}
	}
	return "Removed " + filepath.Clean(landed.Name) + ".", nil
}

// Words of a name that say what it holds, split at underscores, dashes, dots and the capitals of a name written in camel case
var nameWords = regexp.MustCompile(`[A-Z]?[a-z0-9]+|[A-Z]+(?:[^a-z]|$)`)

// Whether a name of a field or a variable says its value is a secret, in any way it is written: OPENAI_API_KEY, apiKey, bot-token
func SecretKey(name string) bool {
	var words []string
	for _, word := range nameWords.FindAllString(strings.NewReplacer("-", "_", ".", "_").Replace(name), -1) {
		words = append(words, strings.Trim(word, "_"))
	}
	joined := strings.ToUpper(strings.Join(words, "_"))
	return redact.SecretName(joined) || strings.Contains(joined, "PASSWORD") || strings.HasSuffix(joined, "APIKEY")
}

// What masks a secret in a kept file
const mask = "[masked]"

// A file as it is kept for the user: JSON with the values of secret named fields and the token shaped values masked, any other text
// with what reads as a secret masked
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

// A value with what is secret in it masked. Secret says the field holding it is named as one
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
