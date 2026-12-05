package tiktoken

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strconv"
)

// ParseRanks returns a rank file's ranks: one token in base64 and its rank on each line. tiktoken writes rank files in this layout, and
// model snapshots ship them in it.
func ParseRanks(contents []byte) (map[string]int, error) {
	ranks := map[string]int{}
	for n, line := range bytes.Split(contents, []byte("\n")) {
		fields := bytes.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil, fmt.Errorf("tiktoken: line %d has %d fields, expected a token and its rank", n+1, len(fields))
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
