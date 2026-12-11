package profile

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// uiLimit caps the JSON size of one ui_meta write, because the metadata rides on every profile listing.
const uiLimit = 64 << 10

// UiWrite is one ui_meta write: keys to store as JSON documents, keys to delete, and the revisions a compare-and-swap expects.
type UiWrite struct {
	// Set stores each key's JSON document; a JSON null deletes the key.
	Set    map[string]string
	Remove []string
	// Compare refuses the whole write unless every key it names has exactly the revision Expected gives it.
	Compare  bool
	Expected map[string]int64
}

// UiConflict is a key whose stored revision differs from the expected one; Missing is true when no revision was expected for it.
type UiConflict struct {
	Expected int64
	Missing  bool
	Actual   int64
}

// UiWritten reports a ui_meta write: whether it applied, the revision of every key it named, and the conflicts that refused it.
type UiWritten struct {
	Applied   bool
	Revisions map[string]int64
	Conflicts map[string]UiConflict
}

// errStale ends a ui_meta update without writing when a revision conflict refuses it.
var errStale = errors.New("stale ui_meta revision")

// SetUiMeta merges w into the profile's ui_meta key by key under the profile.yaml lock. Each key written gets its revision raised by
// one, and revisions are kept after a key is deleted. With Compare, any key whose stored revision differs from the expected one refuses
// the whole write, which is then reported with the conflicts and the current revisions rather than as an error.
func (p *Profiles) SetUiMeta(name string, w UiWrite) (UiWritten, error) {
	canon, err := Canon(name)
	if err != nil {
		return UiWritten{}, err
	}
	keys, incoming, err := uiIncoming(w)
	if err != nil {
		return UiWritten{}, err
	}
	// Profile operations move and delete folders under this lock, so the write never lands in a folder that is going away.
	p.acting.Lock()
	defer p.acting.Unlock()
	if !p.Exists(canon) {
		return UiWritten{}, missing(canon)
	}
	var written UiWritten
	var before, after string
	err = fsx.Update(filepath.Join(p.Dir(canon), metaFile), 0o644, func(data []byte) ([]byte, error) {
		mapping := mappingNode(data)
		held := storedRevisions(mapping)
		written = UiWritten{Revisions: make(map[string]int64, len(keys))}
		for _, key := range keys {
			wanted, ok := w.Expected[key]
			if actual := held[key]; w.Compare && (!ok || wanted < 0 || wanted != actual) {
				if written.Conflicts == nil {
					written.Conflicts = map[string]UiConflict{}
				}
				written.Conflicts[key] = UiConflict{Expected: wanted, Missing: !ok, Actual: actual}
			}
		}
		if len(written.Conflicts) > 0 {
			for _, key := range keys {
				written.Revisions[key] = held[key]
			}
			return nil, errStale
		}
		ui := nested(mapping, uiMeta)
		before = botTitle(ui)
		var errs []error
		for _, key := range keys {
			errs = append(errs, put(ui, key, incoming[key]))
			held[key]++
			written.Revisions[key] = held[key]
		}
		after = botTitle(ui)
		if len(ui.Content) == 0 {
			errs = append(errs, put(mapping, uiMeta, nil))
		}
		errs = append(errs, put(mapping, uiRevisions, held))
		if err := errors.Join(errs...); err != nil {
			return nil, err
		}
		written.Applied = true
		return yaml.Marshal(mapping)
	})
	if errors.Is(err, errStale) {
		return written, nil
	}
	if err != nil {
		return UiWritten{}, err
	}
	if before != after {
		// A client on another machine writing the bot title shows up here, next to that client's own log.
		log.Info().Str("profile", canon).Str("from", before).Str("to", after).Int64("revision", written.Revisions[botMeta]).
			Msg("Bot title changed through profile display metadata")
	}
	return written, nil
}

// uiIncoming validates a ui_meta write and returns its keys, sorted, with the value each one stores (nil deletes).
func uiIncoming(w UiWrite) ([]string, map[string]any, error) {
	incoming := make(map[string]any, len(w.Set)+len(w.Remove))
	sized := make(map[string]json.RawMessage, len(w.Set)+len(w.Remove))
	for key, doc := range w.Set {
		if strings.TrimSpace(key) == "" {
			return nil, nil, &ValueError{"Display metadata keys cannot be blank."}
		}
		value, err := fromJSON(doc)
		if err != nil {
			return nil, nil, &ValueError{fmt.Sprintf("The display metadata value for %s is not valid JSON.", key)}
		}
		incoming[key], sized[key] = value, json.RawMessage(doc)
	}
	for _, key := range w.Remove {
		switch _, set := w.Set[key]; {
		case strings.TrimSpace(key) == "":
			return nil, nil, &ValueError{"Display metadata keys cannot be blank."}
		case set:
			return nil, nil, &ValueError{fmt.Sprintf("The display metadata key %s is both stored and removed in one write.", key)}
		}
		incoming[key], sized[key] = nil, json.RawMessage("null")
	}
	if len(incoming) == 0 {
		return nil, nil, &ValueError{"Send at least one display metadata key to store or remove."}
	}
	data, err := json.Marshal(sized)
	if err != nil {
		return nil, nil, &ValueError{"The display metadata is not valid JSON."}
	}
	if len(data) > uiLimit {
		return nil, nil, &ValueError{fmt.Sprintf("A display metadata write can hold at most 64 KiB, and this one holds %d bytes. Store less "+
			"in it.", len(data))}
	}
	return slices.Sorted(maps.Keys(incoming)), incoming, nil
}

// fromJSON decodes one JSON document, keeping integers as int64 so they are stored in YAML as integers.
func fromJSON(doc string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(doc))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if decoder.More() {
		return nil, errors.New("more than one JSON document")
	}
	return numbered(value), nil
}

// numbered replaces JSON numbers with int64 or float64 values throughout a decoded document.
func numbered(v any) any {
	switch v := v.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		if f, err := v.Float64(); err == nil {
			return f
		}
		return v.String()
	case map[string]any:
		for key, item := range v {
			v[key] = numbered(item)
		}
	case []any:
		for i, item := range v {
			v[i] = numbered(item)
		}
	}
	return v
}

// botTitle returns the bot title stored in a ui_meta mapping, or empty.
func botTitle(ui *yaml.Node) string {
	for i := 0; i+1 < len(ui.Content); i += 2 {
		if ui.Content[i].Value != botMeta {
			continue
		}
		var bots map[string]any
		if ui.Content[i+1].Decode(&bots) == nil {
			return strings.TrimSpace(text(bots["title"]))
		}
		break
	}
	return ""
}
