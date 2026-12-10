package redact

import (
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Connection-string credential redaction for Azure keys (AccountKey, SharedAccessKey, SharedAccessSignature),
// ADO.NET, Npgsql, ODBC, JDBC, and libpq conninfo strings.
// Each grammar uses a linear-time value scanner for ODBC braces, ADO.NET doubled quotes, and libpq backslash escapes.

const (
	// Fixed-width boundary before a connection-string key (start, whitespace, ';', or quote) to prevent quadratic rescanning.
	kvBoundary = `(?<![^` + strs.SpaceClass + `;"'])`
	// Companion connection-string keys required on the same line to disambiguate password= from prose.
	kvKeys = `host|server|data` + blank + `+source|address|addr|network` + blank + `+address|user` + blank +
		`*id|uid|user(?:name)?|database|dbname|hostaddr|initial` + blank + `+catalog|port`
)

var (
	// Azure connection-string key/value matcher. With spaces around '=', requires a >=16-char base64 value containing a digit
	// to avoid matching source code like "this.accountKey = x". SharedAccessSignature captures through its sig= parameter.
	connKey = regexp2.MustCompile(pyCase(`(?<flag>(?<![^;,?&'"`+strs.SpaceClass+`])`+
		`(?:AccountKey|SharedAccessKey|(?<sas>SharedAccessSignature))`+
		`(?:=|(?>[ \t]*)=(?>[ \t]*)(?=[A-Za-z+/]*[0-9])(?=[A-Za-z0-9+/]{16,}={0,2}(?![`+pyWord+`.(]))))`+
		`(?<value>(?(sas)(?>(?:(?!sig=)(?>[^;`+strs.SpaceClass+"'\"&),`|]+)&)*)(?:sig=)?(?>[^;"+strs.SpaceClass+"'\"&),`|]*)"+
		`|[^;`+strs.SpaceClass+`'"&]+))`), regexp2.IgnoreCase)
	// Gate regex checking whether text contains an Azure connection-string key.
	connGate = regexp2.MustCompile(pyCase(`AccountKey|SharedAccessKey|SharedAccessSignature`), regexp2.IgnoreCase)

	// Password key in a connection string, including '=' and surrounding horizontal whitespace.
	kvPassword = regexp2.MustCompile(pyCase(kvBoundary+`(?:password|pwd)[ \t]*=[ \t]*`), regexp2.IgnoreCase)
	// Gate regex checking whether text contains a password= or pwd= assignment.
	kvGate = regexp2.MustCompile(pyCase(`(?:password|pwd)`+blank+`*=`), regexp2.IgnoreCase)
	// Companion key matcher to distinguish connection strings from prose (e.g., "the password= field") or standalone flags.
	kvCompanion = regexp2.MustCompile(pyCase(kvBoundary+`(?:`+kvKeys+`)[ \t]*=`), regexp2.IgnoreCase)
	// Semicolon followed by a recognized connection-string field, distinguishing ADO.NET/ODBC/JDBC from libpq values containing ';'.
	kvSemicolon = regexp2.MustCompile(pyCase(`;[ \t]*(?:`+kvKeys+`|password|pwd|driver|encrypt|pooling|integrated`+blank+`+security|`+
		`trusted_connection|trustservercertificate|sslmode|ssl`+blank+`+mode|timeout|connect(?:ion)?`+blank+`+timeout|application`+blank+
		`+name|search`+blank+`+path)[ \t]*=`), regexp2.IgnoreCase)
	// Template interpolation slot ({0}, {pw}, {cfg['pw']}, {pw!r}); characters like @ $ & # or non-conversion '!' indicate ODBC literals.
	formatSlot = wholeOf(`\{(?>`+blank+`*)(?:[A-Za-z0-9_](?>(?:[^;{}@$&#!]|![rsa](?=(?>`+blank+`*)[:}]))*))?\}`, regexp2.None)
)

// Characters after a quote indicating it closes an outer wrapper string rather than appearing inside a password value.
const wrapperFollowers = " \t\r\n,;)]}>/.+&|"

// closesWrapper reports whether the quote at byte j closes an outer wrapper string.
func closesWrapper(line string, j int) bool {
	return j+1 >= len(line) || strings.IndexByte(wrapperFollowers, line[j+1]) >= 0
}

// valueEnd returns the byte offset where a connection-string value starting at byte i ends in linear time.
// Supports semicolon-delimited grammars (ODBC {...}, ADO.NET doubled quotes, unquoted up to ';') and libpq conninfo.
func valueEnd(line string, i int, semicolon bool) int {
	n := len(line)
	if i >= n {
		return i
	}
	c := line[i]
	if semicolon {
		switch c {
		case '{':
			for j := i + 1; j < n; j++ {
				if line[j] == '}' {
					if j+1 < n && line[j+1] == '}' {
						j++
						continue
					}
					return j + 1
				}
			}
			return n
		case '"', '\'':
			for j := i + 1; j < n; j++ {
				if line[j] == c {
					if j+1 < n && line[j+1] == c {
						j++
						continue
					}
					return j + 1
				}
			}
			return n
		}
		j := i
		for j < n && line[j] != ';' && line[j] != '\r' && line[j] != '\n' && !((line[j] == '"' || line[j] == '\'') && closesWrapper(line, j)) {
			j++
		}
		for j > i && (line[j-1] == ' ' || line[j-1] == '\t') {
			j--
		}
		return j
	}
	if c == '"' || c == '\'' {
		for j := i + 1; j < n; j++ {
			if line[j] == '\\' {
				j++
				continue
			}
			if line[j] == c {
				return j + 1
			}
		}
		return n
	}
	j := i
	for j < n {
		if line[j] == '\\' {
			j += 2
			continue
		}
		if b := line[j]; b == ' ' || b == '\t' || b == '\r' || b == '\n' || (b == '"' || b == '\'') && closesWrapper(line, j) {
			break
		}
		j++
	}
	return min(j, n)
}

// kvLine masks password values in a connection-string line when a companion key is present.
// Skips empty values, libpq keys with whitespace only after '=', and code templates without nested password keys.
func kvLine(line string, code bool) string {
	if !hit(kvGate, line) || !hit(kvCompanion, line) {
		return line
	}
	semicolon := hit(kvSemicolon, line)
	// Byte spans [start, end, eqOffset] for each password key on the line.
	var keys [][3]int
	each(kvPassword, line, func(m *regexp2.Match) bool {
		start, length := m.ByteRange()
		keys = append(keys, [3]int{start, start + length, start + strings.LastIndexByte(line[start:start+length], '=')})
		return true
	})
	var b strings.Builder
	pos, scanned := 0, 0
	for i, key := range keys {
		if key[0] < scanned {
			continue
		}
		vstart := key[1]
		vend := valueEnd(line, vstart, semicolon)
		value := line[vstart:vend]
		if value == "" || !semicolon && (line[vstart-1] == ' ' || line[vstart-1] == '\t') && line[key[2]-1] != ' ' && line[key[2]-1] != '\t' {
			continue
		}
		// Advance scanned after the prose check so "pwd= password=x" still masks x.
		scanned = vend
		bare := strings.Trim(value, `"'`)
		// Check whether a subsequent password key appears inside this value.
		inside := i+1 < len(keys) && keys[i+1][2] < vend
		if code && (strings.HasPrefix(bare, "{") || strings.HasPrefix(bare, "${")) && strings.HasSuffix(bare, "}") &&
			(!semicolon || strings.HasPrefix(bare, "${") || full(formatSlot, bare)) && !inside {
			continue
		}
		masked := "***"
		switch {
		case value[0] == '{' && semicolon:
			masked = "{***}"
		case (value[0] == '"' || value[0] == '\'') && len(value) > 1 && value[len(value)-1] == value[0]:
			masked = value[:1] + "***" + value[:1]
		}
		b.WriteString(line[pos:vstart])
		b.WriteString(masked)
		pos = vend
	}
	if b.Len() == 0 {
		return line
	}
	b.WriteString(line[pos:])
	return b.String()
}

// kvStrings masks connection-string passwords line by line while preserving Python-compatible line endings.
func kvStrings(text string, code bool) string {
	var b strings.Builder
	changed := false
	for start := 0; start < len(text); {
		end := lineEnd(text, start)
		line := text[start:end]
		out := kvLine(line, code)
		changed = changed || out != line
		b.WriteString(out)
		start = end
	}
	if !changed {
		return text
	}
	return b.String()
}

// lineEnd returns the byte offset immediately after the line starting at byte i, including its line ending.
func lineEnd(text string, i int) int {
	for j := i; j < len(text); {
		r, size := utf8.DecodeRuneInString(text[j:])
		switch r {
		case '\r':
			if j+1 < len(text) && text[j+1] == '\n' {
				return j + 2
			}
			return j + 1
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			return j + size
		}
		j += size
	}
	return len(text)
}
