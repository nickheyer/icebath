package tokenizers

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	tokenize "github.com/lotekrelay/icebath/v2/pkg/tokenizers"
)

// byteBPE is the tokenizer.ggml.model value the GGUF specification gives byte-level BPE files.
const byteBPE = "gpt2"

// writeGGUF writes a GGUF file at path holding the string metadata meta and the vocabulary 1, 2, 3, 12 and 123 with the merges that
// join 1, 2 and 3 into 123.
func writeGGUF(t *testing.T, path string, meta map[string]string) {
	t.Helper()
	const (
		stringType = 8
		arrayType  = 9
	)
	lists := map[string][]string{"tokenizer.ggml.tokens": {"1", "2", "3", "12", "123"}, "tokenizer.ggml.merges": {"1 2", "12 3"}}
	var file bytes.Buffer
	put := func(v any) { _ = binary.Write(&file, binary.LittleEndian, v) }
	text := func(s string) {
		put(uint64(len(s)))
		file.WriteString(s)
	}
	file.WriteString("GGUF")
	put(uint32(3))
	put(uint64(0))
	put(uint64(len(meta) + len(lists)))
	for _, key := range slices.Sorted(maps.Keys(meta)) {
		text(key)
		put(uint32(stringType))
		text(meta[key])
	}
	for _, key := range slices.Sorted(maps.Keys(lists)) {
		text(key)
		put(uint32(arrayType))
		put(uint32(stringType))
		put(uint64(len(lists[key])))
		for _, value := range lists[key] {
			text(value)
		}
	}
	if err := os.WriteFile(path, file.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// encoded returns the token IDs m gives text.
func encoded(t *testing.T, m *Model, text string) []int {
	t.Helper()
	e, err := m.Tokenizer().Encode(text, tokenize.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return e.IDs
}

// TestAGGUFLearnsItsPreTokenizerFromItsRepository verifies a byte-level BPE GGUF file stating a pre-tokenizer this package does not
// hold tokenizes its own vocabulary with the pre-tokenizer of its source repository's tokenizer.json, that a file stating the same one
// without a repository then tokenizes exactly from what was learned, and that removing the repository's cached files forgets it.
func TestAGGUFLearnsItsPreTokenizerFromItsRepository(t *testing.T) {
	const repo = "vendor-a/model-a"
	const commit = "3333333333333333333333333333333333333333"
	// The repository splits digits one by one, which the file's merges joining 1, 2 and 3 never cross.
	tok := []byte(`{"version":"1.0","normalizer":null,"pre_tokenizer":{"type":"Sequence","pretokenizers":[{"type":"Split",` +
		`"pattern":{"Regex":"\\p{N}"},"behavior":"Isolated","invert":false},{"type":"ByteLevel","add_prefix_space":false,` +
		`"trim_offsets":true,"use_regex":false}]},"decoder":{"type":"ByteLevel"},"model":{"type":"BPE","vocab":{"x":0},"merges":[]}}`)
	host, cfg := hubFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/" + repo + "/revision/main":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": repo, "sha": commit,
				"siblings": []map[string]any{{"rfilename": "tokenizer.json", "blobId": blobID(tok), "size": len(tok)}}})
		case "/" + repo + "/resolve/" + commit + "/tokenizer.json":
			_, _ = w.Write(tok)
		default:
			http.NotFound(w, r)
		}
	})
	dir := t.TempDir()
	sourced, lone := filepath.Join(dir, "sourced.gguf"), filepath.Join(dir, "lone.gguf")
	writeGGUF(t, sourced, map[string]string{"tokenizer.ggml.model": byteBPE, "tokenizer.ggml.pre": "pre-a",
		"general.source.repo_url": "https://huggingface.co/" + repo})
	writeGGUF(t, lone, map[string]string{"tokenizer.ggml.model": byteBPE, "tokenizer.ggml.pre": "pre-a"})

	m, err := host.path(agreedTo(context.Background()), cfg, Source{Path: sourced}, false)
	if err != nil {
		t.Fatalf("path(sourced) error = %v", err)
	}
	if got := encoded(t, m, "123"); !slices.Equal(got, []int{0, 1, 2}) || m.Name() != repo {
		t.Errorf("sourced file %s encoded 123 as %v, want [0 1 2] from %s", m.Name(), got, repo)
	}
	m, err = host.path(context.Background(), cfg, Source{Path: lone}, true)
	if err != nil {
		t.Fatalf("path(lone) error = %v", err)
	}
	if got := encoded(t, m, "123"); !slices.Equal(got, []int{0, 1, 2}) {
		t.Errorf("file without a repository encoded 123 as %v, want [0 1 2] from the learned pre-tokenizer", got)
	}

	kept := host.Kept()
	if len(kept) != 1 {
		t.Fatalf("Kept() = %+v, want the one repository", kept)
	}
	if err := host.Remove(kept[0]); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if _, ok := host.learned("pre-a"); ok {
		t.Fatal("removing the repository kept the pre-tokenizer learned from it")
	}
	m, err = host.path(context.Background(), cfg, Source{Path: lone}, true)
	if err != nil {
		t.Fatalf("path(lone) after Remove error = %v", err)
	}
	if got := encoded(t, m, "123"); !slices.Equal(got, []int{4}) {
		t.Errorf("file without a repository or learned pre-tokenizer encoded 123 as %v, want the generic split's [4]", got)
	}
}
