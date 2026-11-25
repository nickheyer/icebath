package tiktoken

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Ranks of a rank file: one token in base64 and its rank on each line, as tiktoken writes them and models such as Kimi ship them
func ParseRanks(contents []byte) (map[string]int, error) {
	ranks := map[string]int{}
	for n, line := range bytes.Split(contents, []byte("\n")) {
		fields := bytes.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("tiktoken: line %d holds %d fields, where a token and its rank are two", n+1, len(fields))
		}
		token, err := base64.StdEncoding.DecodeString(string(fields[0]))
		if err != nil {
			return nil, fmt.Errorf("tiktoken: line %d: %w", n+1, err)
		}
		rank, err := strconv.Atoi(string(fields[1]))
		if err != nil {
			return nil, fmt.Errorf("tiktoken: line %d: %w", n+1, err)
		}
		ranks[string(token)] = rank
	}
	return ranks, nil
}

// The byte each character of GPT-2's data-gym files stands for: the printable bytes themselves, the rest from U+0100 up in byte order
func dataGymBytes() (map[rune]byte, []byte) {
	toByte := map[rune]byte{}
	var order []byte
	printable := func(b int) bool { return b >= 0x21 && b <= 0x7E || b >= 0xA1 && b <= 0xAC || b >= 0xAE }
	for b := 0; b < 256; b++ {
		if printable(b) {
			toByte[rune(b)] = byte(b)
			order = append(order, byte(b))
		}
	}
	n := 0
	for b := 0; b < 256; b++ {
		if !printable(b) {
			toByte[rune(256+n)] = byte(b)
			order = append(order, byte(b))
			n++
		}
	}
	return toByte, order
}

// Ranks of GPT-2's original files: the merges of vocab.bpe ranked after the 256 single bytes, checked against encoder.json as tiktoken
// checks them, since the ranks are only right when both say the same
func DataGym(vocabBPE, encoderJSON []byte) (map[string]int, error) {
	toByte, order := dataGymBytes()
	decode := func(s string) (string, error) {
		var b strings.Builder
		for _, r := range s {
			c, ok := toByte[r]
			if !ok {
				return "", fmt.Errorf("tiktoken: %q holds a character no byte stands for", s)
			}
			b.WriteByte(c)
		}
		return b.String(), nil
	}
	ranks := make(map[string]int, 50257)
	for i, b := range order {
		ranks[string([]byte{b})] = i
	}
	lines := strings.Split(string(vocabBPE), "\n")
	if len(lines) < 2 {
		return nil, fmt.Errorf("tiktoken: vocab.bpe holds no merges")
	}
	n := len(ranks)
	for i, line := range lines[1 : len(lines)-1] {
		first, second, ok := strings.Cut(line, " ")
		if !ok || strings.Contains(second, " ") {
			return nil, fmt.Errorf("tiktoken: vocab.bpe line %d is not two tokens", i+2)
		}
		a, err := decode(first)
		if err != nil {
			return nil, err
		}
		b, err := decode(second)
		if err != nil {
			return nil, err
		}
		ranks[a+b] = n
		n++
	}
	var encoder map[string]int
	if err := json.Unmarshal(encoderJSON, &encoder); err != nil {
		return nil, fmt.Errorf("tiktoken: encoder.json: %w", err)
	}
	delete(encoder, "<|endoftext|>")
	delete(encoder, "<|startoftext|>")
	if len(encoder) != len(ranks) {
		return nil, fmt.Errorf("tiktoken: encoder.json ranks %d tokens where vocab.bpe ranks %d", len(encoder), len(ranks))
	}
	for token, rank := range encoder {
		raw, err := decode(token)
		if err != nil {
			return nil, err
		}
		if got, ok := ranks[raw]; !ok || got != rank {
			return nil, fmt.Errorf("tiktoken: encoder.json ranks %q at %d where vocab.bpe ranks it otherwise", token, rank)
		}
	}
	return ranks, nil
}
