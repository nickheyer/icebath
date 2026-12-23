package migrate

import (
	"encoding/base32"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Local Grok Bot Electron data and cache paths.
var (
	dataFolders = []string{"AppData/Roaming/Grok Bot", "Library/Application Support/Grok Bot", ".config/Grok Bot"}
	cacheFolder = "sand-client-persistence"
	slicePrefix = "sand.client.slice."
)

// cache stores bot names and routine names extracted from the local Grok Bot cache.
type cache struct {
	bots, routineBots []string
	routines          map[string][]string
}

// sliceID decodes the unpadded base32 slice filename into its key string, or "" if invalid.
func sliceID(path string) string {
	name := filepath.Base(path)
	stem := strings.ToUpper(strings.TrimSuffix(name, filepath.Ext(name)))
	if pad := len(stem) % 8; pad != 0 {
		stem += strings.Repeat("=", 8-pad)
	}
	raw, err := base32.StdEncoding.DecodeString(stem)
	if err != nil || !utf8.Valid(raw) {
		return ""
	}
	return string(raw)
}

// sliceValue parses a cache slice blob JSON object and returns its value map, or nil on error.
func sliceValue(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return nil
	}
	var envelope map[string]any
	if json.Unmarshal(data, &envelope) != nil {
		return nil
	}
	value, _ := envelope["value"].(map[string]any)
	return value
}

// readCache reads known bots and routine names from the local Grok Bot client cache under home.
func readCache(home string) cache {
	out := cache{routines: map[string][]string{}}
	folder := ""
	for _, data := range dataFolders {
		if path := filepath.Join(home, data, cacheFolder); fsx.IsDir(path) {
			folder = path
			break
		}
	}
	if folder == "" {
		return out
	}
	blobs, _ := filepath.Glob(filepath.Join(folder, "*.blob"))
	slices.Sort(blobs)
	files := map[string]string{}
	var kinds []string
	for _, path := range blobs {
		id := sliceID(path)
		if !strings.HasPrefix(id, slicePrefix+"account.") {
			continue
		}
		parts := strings.SplitN(id[len(slicePrefix):], ".", 3)
		if len(parts) != 3 {
			continue
		}
		kind, err := url.PathUnescape(parts[2])
		if err != nil {
			kind = parts[2]
		}
		if _, seen := files[kind]; !seen {
			kinds = append(kinds, kind)
		}
		files[kind] = path
	}
	names := map[string]string{}
	var order []string
	if path, ok := files["roster.last-roster"]; ok {
		rows, _ := sliceValue(path)["rows"].([]any)
		for i, raw := range rows {
			row, _ := raw.(map[string]any)
			name := migrate.Text(row["name"])
			if row == nil || migrate.Truth(row["isGroup"]) || name == "" {
				continue
			}
			id := migrate.Text(row["id"])
			if id == "" {
				id = "\x00row " + strconv.Itoa(i)
			}
			if _, seen := names[id]; !seen {
				order = append(order, id)
			}
			names[id] = name
		}
	}
	for _, id := range order {
		out.bots = append(out.bots, names[id])
	}
	for _, kind := range kinds {
		id := kind[strings.LastIndex(kind, ".")+1:]
		bot, known := names[id]
		if !strings.HasPrefix(kind, "transcript.replicas.") || !known {
			continue
		}
		entries, _ := sliceValue(files[kind])["entries"].([]any)
		seen := map[string]string{}
		var keys []string
		for _, raw := range entries {
			entry, _ := raw.(map[string]any)
			event, _ := entry["event"].(map[string]any)
			if migrate.Text(event["type"]) != "automation-changed" {
				continue
			}
			key := migrate.Text(event["automationId"])
			if key == "" {
				key = migrate.Text(event["automationName"])
			}
			if key == "" {
				continue
			}
			if migrate.Text(event["action"]) == "deleted" {
				delete(seen, key)
				keys = slices.DeleteFunc(keys, func(k string) bool { return k == key })
				continue
			}
			if _, had := seen[key]; !had {
				keys = append(keys, key)
			}
			seen[key] = strings.TrimSpace(migrate.Text(event["automationName"]))
			if seen[key] == "" {
				seen[key] = key
			}
		}
		if len(keys) == 0 {
			continue
		}
		if _, had := out.routines[bot]; !had {
			out.routineBots = append(out.routineBots, bot)
		}
		var routines []string
		for _, key := range keys {
			routines = append(routines, seen[key])
		}
		out.routines[bot] = routines
	}
	return out
}
