package server

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// envMasked returns data, the text of the profile .env file, with the value of each secret variable replaced by the mask and every
// other byte as written: a ${NAME} reference, the export word, the quotes around a value and a comment after it stay.
func (s *service) envMasked(cfg *config.Config, data []byte) string {
	data = config.Recoded(data)
	var out strings.Builder
	from := 0
	for _, one := range config.Assignments(data) {
		if one.Value == "" || config.Reference(one.Value) || !s.secretVariable(cfg, one.Name) {
			continue
		}
		start, stop, ok := valueSpan(data[one.Start:one.End])
		if !ok {
			out.Write(data[from:one.Start])
			out.WriteString(one.Name + "=" + config.Hidden)
			from = one.End
			continue
		}
		out.Write(data[from : one.Start+start])
		out.WriteString(config.Hidden)
		from = one.Start + stop
	}
	out.Write(data[from:])
	return out.String()
}

// valueSpan finds the value in line, the text of one NAME=value assignment of a .env file from the start of its line to the end of its
// value's last line, and returns where the value starts and stops: inside its quotes for a quoted value, before a comment after it
// for one without quotes. It reports false for a line it cannot read that way.
func valueSpan(line []byte) (int, int, bool) {
	i := past(line, 0)
	if rest := line[i:]; len(rest) > len("export") && string(rest[:len("export")]) == "export" && inline(rest[len("export")]) {
		i = past(line, i+len("export"))
	}
	switch {
	case i < len(line) && line[i] == '\'':
		closing := slices.Index(line[i+1:], '\'')
		if closing < 0 {
			return 0, 0, false
		}
		i += closing + 2
	default:
		for i < len(line) && line[i] != '=' && line[i] != '#' && !inline(line[i]) && !breaks(line[i]) {
			i++
		}
	}
	i = past(line, i)
	if i >= len(line) || line[i] != '=' {
		return 0, 0, false
	}
	i = past(line, i+1)
	if i >= len(line) {
		return 0, 0, false
	}
	if quote := line[i]; quote == '\'' || quote == '"' {
		for q := i + 1; q < len(line); q++ {
			switch line[q] {
			case '\\':
				q++
			case quote:
				return i + 1, q, true
			}
		}
		return 0, 0, false
	}
	stop := len(line)
	if cut := slices.IndexFunc(line[i:], breaks); cut >= 0 {
		stop = i + cut
	}
	for at := i + 1; at < stop; at++ {
		if line[at] == '#' && inline(line[at-1]) {
			stop = at
			break
		}
	}
	for stop > i && inline(line[stop-1]) {
		stop--
	}
	return i, stop, stop > i
}

// past returns the index of the first byte of line at or after i that is not a space or a tab.
func past(line []byte, i int) int {
	for i < len(line) && inline(line[i]) {
		i++
	}
	return i
}

// inline reports whether b is a space or a tab.
func inline(b byte) bool {
	return b == ' ' || b == '\t' || b == '\f' || b == '\v'
}

// breaks reports whether b ends a line.
func breaks(b byte) bool {
	return b == '\n' || b == '\r'
}

// envRestored returns text, the new text of the profile .env file, with the mask written as the value of a secret variable replaced by
// the value before holds for it, so a masked secret sent back keeps what it stores. A mask with no stored value behind it stays, and the
// write refuses it.
func (s *service) envRestored(cfg *config.Config, text []byte, before map[string]string) []byte {
	var out []byte
	from := 0
	for _, one := range config.Assignments(text) {
		stored, had := before[one.Name]
		if one.Value != config.Hidden || !had || !s.secretVariable(cfg, one.Name) {
			continue
		}
		start, stop, ok := valueSpan(text[one.Start:one.End])
		if !ok {
			continue
		}
		start, stop = one.Start+start, one.Start+stop
		value := envQuoted(stored)
		if start > 0 && (text[start-1] == '"' || text[start-1] == '\'') {
			value = escapedIn(stored, text[start-1])
		}
		out = append(out, text[from:start]...)
		out = append(out, value...)
		from = stop
	}
	return append(out, text[from:]...)
}

// envQuoted writes value as a .env value: as it is when it holds no quote, hash or space, else double-quoted with its backslashes and
// double quotes escaped.
func envQuoted(value string) string {
	if value == "" || !strings.ContainsAny(value, "#\"' \t\r\n\f\v") {
		return value
	}
	return `"` + escapedIn(value, '"') + `"`
}

// escapedIn writes value to stand between two quote characters of a .env file, escaping its backslashes and the quote.
func escapedIn(value string, quote byte) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), string(quote), `\`+string(quote))
}

// writeEnv replaces the text of the profile .env file with text, each masked secret variable keeping the value the file holds, once
// every variable the text adds, changes or removes passes the checks Set and Unset give one: a masked copy of a key, a variable that
// controls how icebath starts and one an administrator sets are refused, and nothing is written when one is.
func (s *service) writeEnv(cfg *config.Config, text []byte) (*configv1.WriteResponse, error) {
	text = config.Recoded(text)
	var names []string
	var changed, removed []envChange
	err := cfg.UpdateEnv(func(old []byte) ([]byte, error) {
		names, changed, removed = nil, nil, nil
		before, _ := config.ParseDotenv(config.Recoded(old))
		restored := s.envRestored(cfg, text, before)
		after, _ := config.ParseDotenv(restored)
		all := maps.Clone(before)
		maps.Copy(all, after)
		for _, name := range slices.Sorted(maps.Keys(all)) {
			was, had := before[name]
			now, has := after[name]
			switch {
			case has && (!had || was != now):
				if locked := cfg.EnvLock(name); locked != nil {
					return nil, refusal(locked, connect.CodePermissionDenied)
				}
				declared := s.providerKey(name) || settingSecret(cfg, name)
				if err := credential.EnvRefusal(name, now, declared, was, cfg.Getenv(name)); err != nil {
					return nil, refusal(err, connect.CodeInvalidArgument)
				}
				if err := cfg.EnvWritable(name); err != nil {
					return nil, refusal(err, connect.CodeInvalidArgument)
				}
				changed = append(changed, envChange{key: name, name: name, value: now, old: was, had: had})
			case had && !has:
				if locked := cfg.EnvLock(name); locked != nil {
					return nil, refusal(locked, connect.CodePermissionDenied)
				}
				removed = append(removed, envChange{key: name, name: name, old: was, had: true})
			default:
				continue
			}
			// Settings files that do not parse would keep a copy of the variable that the write could not drop.
			if err := cfg.Writable(name); err != nil {
				return nil, refusal(err, connect.CodeFailedPrecondition)
			}
			names = append(names, name)
		}
		return restored, nil
	})
	if err != nil {
		return nil, refusal(err, connect.CodeFailedPrecondition)
	}
	for _, change := range changed {
		if err := s.settled(cfg, change); err != nil {
			return nil, err
		}
	}
	for _, change := range removed {
		if _, err := dropCopies(cfg, change.key); err != nil {
			return nil, refusal(err, connect.CodeFailedPrecondition)
		}
		if s.credentialKey(cfg, change.key) {
			if _, err := s.credentials.Removed(cfg, change.name, change.old); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, sentence(err.Error()))
			}
		}
	}
	return &configv1.WriteResponse{Problem: envProblem(text), Changed: int32(len(names)), ChangedNames: names}, nil
}

// envProblem says which lines of text, the text of a .env file, set nothing because they are not NAME=value lines, or is empty when
// every line reads.
func envProblem(text []byte) string {
	lines := config.Malformed(text)
	switch len(lines) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("Line %d is not a NAME=value line, so it sets nothing. Close every quote, and put only a comment after a "+
			"closing quote.", lines[0])
	}
	numbers := make([]string, len(lines))
	for i, line := range lines {
		numbers[i] = strconv.Itoa(line)
	}
	return fmt.Sprintf("Lines %s are not NAME=value lines, so they set nothing. Close every quote, and put only a comment after a "+
		"closing quote.", strings.Join(numbers, ", "))
}

// seedEnv creates the profile .env file, empty and readable only by its owner, when it is missing.
func seedEnv(cfg *config.Config) (*configv1.SeedResponse, error) {
	created := false
	err := cfg.UpdateEnv(func(old []byte) ([]byte, error) {
		created = old == nil
		return old, nil
	})
	if err != nil {
		return nil, refusal(err, connect.CodeFailedPrecondition)
	}
	return &configv1.SeedResponse{Seeded: created}, nil
}
