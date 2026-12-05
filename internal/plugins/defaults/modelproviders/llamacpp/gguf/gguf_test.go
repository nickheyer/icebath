package gguf

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"
)

// fixture writes a GGUF header for the test: metadata pairs in order, then the tensor table.
type fixture struct {
	b     bytes.Buffer
	pairs int
	body  bytes.Buffer
	infos bytes.Buffer
	n     int
}

func (f *fixture) text(w *bytes.Buffer, s string) {
	binary.Write(w, binary.LittleEndian, uint64(len(s)))
	w.WriteString(s)
}

func (f *fixture) str(key, value string) {
	f.text(&f.body, key)
	binary.Write(&f.body, binary.LittleEndian, uint32(typeString))
	f.text(&f.body, value)
	f.pairs++
}

func (f *fixture) u32(key string, value uint32) {
	f.text(&f.body, key)
	binary.Write(&f.body, binary.LittleEndian, uint32(4))
	binary.Write(&f.body, binary.LittleEndian, value)
	f.pairs++
}

func (f *fixture) strings(key string, values []string) {
	f.text(&f.body, key)
	binary.Write(&f.body, binary.LittleEndian, uint32(typeArray))
	binary.Write(&f.body, binary.LittleEndian, uint32(typeString))
	binary.Write(&f.body, binary.LittleEndian, uint64(len(values)))
	for _, v := range values {
		f.text(&f.body, v)
	}
	f.pairs++
}

// tensor adds an F32 tensor of the dimensions.
func (f *fixture) tensor(name string, dims ...uint64) {
	f.text(&f.infos, name)
	binary.Write(&f.infos, binary.LittleEndian, uint32(len(dims)))
	for _, d := range dims {
		binary.Write(&f.infos, binary.LittleEndian, d)
	}
	binary.Write(&f.infos, binary.LittleEndian, uint32(0))
	binary.Write(&f.infos, binary.LittleEndian, uint64(0))
	f.n++
}

func (f *fixture) bytes() []byte {
	var out bytes.Buffer
	out.WriteString("GGUF")
	binary.Write(&out, binary.LittleEndian, uint32(3))
	binary.Write(&out, binary.LittleEndian, uint64(f.n))
	binary.Write(&out, binary.LittleEndian, uint64(f.pairs))
	out.Write(f.body.Bytes())
	out.Write(f.infos.Bytes())
	return out.Bytes()
}

// modelFixture returns the header of a made-up model with a vocabulary of the tokens.
func modelFixture(tokens []string) []byte {
	f := &fixture{}
	f.str("general.architecture", "arch-a")
	f.str("general.name", "Model A")
	f.u32("general.file_type", 15)
	f.str("general.source.repo_url", "https://huggingface.co/vendor/model-b")
	f.u32("arch-a.block_count", 2)
	f.u32("arch-a.context_length", 4096)
	f.u32("arch-a.embedding_length", 64)
	f.u32("arch-a.attention.head_count", 4)
	f.u32("arch-a.attention.head_count_kv", 2)
	f.u32("arch-a.expert_count", 4)
	f.u32("arch-a.expert_used_count", 1)
	f.str("tokenizer.ggml.model", "vocab-kind-a")
	f.strings("tokenizer.ggml.tokens", tokens)
	f.str("tokenizer.chat_template", "{% for m in messages %}{{ m.content }}{% endfor %}")
	f.tensor("token_embd.weight", 64, 10)
	f.tensor("blk.0.ffn_up_exps.weight", 64, 4)
	f.tensor("blk.0.attn_q.weight", 64, 64)
	return f.bytes()
}

func vocabulary(n int, prefix string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	return out
}

func TestDecodeReadsTheMetadataAndTensorTable(t *testing.T) {
	h, err := Decode(bytes.NewReader(modelFixture(vocabulary(5000, "t"))), "model-a.gguf")
	if err != nil {
		t.Fatal(err)
	}
	if h.Architecture() != "arch-a" || h.Layers() != 2 || h.Trained() != 4096 || h.Experts() != 4 || h.ExpertsUsed() != 1 {
		t.Fatalf("the metadata reads as %s, %d blocks, %d trained, %d experts, %d used", h.Architecture(), h.Layers(), h.Trained(),
			h.Experts(), h.ExpertsUsed())
	}
	if h.Vocab() != 5000 || h.VocabDigest() == "" {
		t.Fatalf("the vocabulary reads as %d tokens with the digest %q", h.Vocab(), h.VocabDigest())
	}
	if h.TensorBytes != 4*(640+256+4096) || h.EmbeddingBytes != 4*640 || h.ExpertBytes != 4*256 {
		t.Fatalf("the tensors read as %d bytes, %d embedding, %d experts", h.TensorBytes, h.EmbeddingBytes, h.ExpertBytes)
	}
	if h.Quant() != "Q4_K_M" {
		t.Fatalf("the file type reads as %q", h.Quant())
	}
	if got := h.Repos(); !slices.Equal(got, []string{"vendor/model-b"}) {
		t.Fatalf("the repositories read as %v", got)
	}
	if h.Network() != "arch-a/2/64" {
		t.Fatalf("the network reads as %q", h.Network())
	}
	if facts := h.Facts(); facts.Name != "Model A" || !facts.Abilities.Known || facts.Abilities.Thinks || facts.Abilities.Tools {
		t.Fatalf("the facts read as %+v", facts)
	}
}

func TestPeekStopsAtTheVocabulary(t *testing.T) {
	h, err := Peek(bytes.NewReader(modelFixture(vocabulary(5000, "t"))), "model-a-Q8_0.gguf")
	if err != nil {
		t.Fatal(err)
	}
	if !h.Partial || h.Architecture() != "arch-a" || h.Network() != "arch-a/2/64" {
		t.Fatalf("the peek reads as partial %v, %s", h.Partial, h.Network())
	}
	if _, read := h.Metadata["tokenizer.ggml.tokens"]; read || h.TensorBytes != 0 {
		t.Fatal("the peek read past the first tokenizer key")
	}
	if h.Quant() != "Q8_0" {
		t.Fatalf("the name's quantization reads as %q", h.Quant())
	}
}

func TestVocabularyDigestsTellVocabulariesApart(t *testing.T) {
	read := func(tokens []string) string {
		h, err := Decode(bytes.NewReader(modelFixture(tokens)), "model-a.gguf")
		if err != nil {
			t.Fatal(err)
		}
		return h.VocabDigest()
	}
	same, again, other := read(vocabulary(5000, "t")), read(vocabulary(5000, "t")), read(vocabulary(5000, "u"))
	if same != again || same == other {
		t.Fatalf("the digests are %q, %q and %q", same, again, other)
	}
	if short := read(vocabulary(10, "t")); short == "" || short == same {
		t.Fatalf("a short vocabulary's digest is %q", short)
	}
}

func TestHubRepo(t *testing.T) {
	cases := map[string]string{
		"https://huggingface.co/vendor/model-b":           "vendor/model-b",
		"https://huggingface.co/vendor/model-b/tree/main": "vendor/model-b",
		"https://example.com/vendor/model-b":              "",
		"https://huggingface.co/vendor":                   "",
	}
	for address, want := range cases {
		if got := HubRepo(address); got != want {
			t.Errorf("%s: %q, want %q", address, got, want)
		}
	}
}
