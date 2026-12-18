package tokenizers

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// symbolRunSplit splits runs of punctuation and math or logic symbols.
const symbolRunSplit = `[\p{P}\$\+<=>\^~\|]+`

// ggufDefaultPre lists the generic byte-level BPE pre-tokenizer split patterns, which files stating no pre-tokenizer or the default one
// use, and which serve as the fallback when no tokenizer.json describing a stated pre-tokenizer is at hand.
var ggufDefaultPre = []string{symbolRunSplit, ByteLevelSplit, `\p{N}+`, `[0-9][0-9][0-9]`}

// Pre holds the parts of a byte-level BPE tokenizer.json that do not depend on its vocabulary: the format version its patterns are read
// in, the normalizer, the pre-tokenizer, the decoder, and the settings of its BPE model. A GGUF file names its pre-tokenizer only by its
// tokenizer.ggml.pre identifier, so a Pre read from the tokenizer.json of a model that states the same identifier makes the file's own
// vocabulary, merges, and special tokens tokenize exactly as that model does.
type Pre struct {
	// Stated is the tokenizer.ggml.pre identifier of the GGUF files the Pre serves.
	Stated       string          `json:"stated"`
	Version      string          `json:"version,omitempty"`
	Normalizer   json.RawMessage `json:"normalizer,omitempty"`
	PreTokenizer json.RawMessage `json:"pre_tokenizer,omitempty"`
	Decoder      json.RawMessage `json:"decoder,omitempty"`
	// Model is the BPE model object without its vocabulary and merges.
	Model json.RawMessage `json:"model"`
}

// PreOf reads the vocabulary-independent parts of the byte-level BPE tokenizer.json in data for GGUF files stating stated. It refuses a
// tokenizer.json whose model is not BPE or that never maps text to byte-level characters, since a GGUF byte-level vocabulary holds
// tokens only in that form.
func PreOf(stated string, data []byte) (Pre, error) {
	if stated == "" {
		return Pre{}, errors.New("tokenizers: a pre-tokenizer read from tokenizer.json needs the GGUF identifier it serves")
	}
	var doc struct {
		Version      string                     `json:"version"`
		Normalizer   json.RawMessage            `json:"normalizer"`
		PreTokenizer json.RawMessage            `json:"pre_tokenizer"`
		Decoder      json.RawMessage            `json:"decoder"`
		Model        map[string]json.RawMessage `json:"model"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return Pre{}, fmt.Errorf("tokenizers: tokenizer.json: %w", err)
	}
	var kind string
	byteLevel := false
	if err := firstErr(field(doc.Model, "type", &kind), field(doc.Model, "byte_level", &byteLevel)); err != nil {
		return Pre{}, err
	}
	if _, merges := doc.Model["merges"]; kind != "BPE" && (kind != "" || !merges) {
		return Pre{}, fmt.Errorf("tokenizers: tokenizer.json model %q is not BPE, so it cannot describe GGUF pre-tokenizer %q", kind, stated)
	}
	if !byteLevel && !bytesFirst(doc.PreTokenizer) {
		return Pre{}, fmt.Errorf("tokenizers: tokenizer.json never maps text to byte-level characters, so it cannot describe GGUF "+
			"pre-tokenizer %q", stated)
	}
	settings := map[string]json.RawMessage{}
	for key, value := range doc.Model {
		if key != "vocab" && key != "merges" {
			settings[key] = value
		}
	}
	settings["type"] = json.RawMessage(`"BPE"`)
	model, err := json.Marshal(settings)
	if err != nil {
		return Pre{}, err
	}
	return Pre{Stated: stated, Version: doc.Version, Normalizer: doc.Normalizer, PreTokenizer: doc.PreTokenizer, Decoder: doc.Decoder,
		Model: model}, nil
}

// bytesFirst reports whether a tokenizer.json pre-tokenizer, or one in its sequence, is a ByteLevel step mapping text to byte-level
// characters.
func bytesFirst(raw json.RawMessage) bool {
	if isNull(raw) {
		return false
	}
	var node struct {
		Type          string            `json:"type"`
		Pretokenizers []json.RawMessage `json:"pretokenizers"`
	}
	if json.Unmarshal(raw, &node) != nil {
		return false
	}
	return node.Type == "ByteLevel" || slices.ContainsFunc(node.Pretokenizers, bytesFirst)
}
