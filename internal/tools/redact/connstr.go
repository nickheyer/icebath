package redact

import (
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Credentials of keyword and value connection strings, the forms the URL passes never see: the Azure keys AccountKey, SharedAccessKey
// and SharedAccessSignature, ADO.NET, Npgsql, ODBC and JDBC strings such as Host=db;Password=..., and libpq conninfo such as
// host=db password=... as psql takes it. A .NET connection string that kubectl get configmap, cat appsettings.json or env prints holds
// its password verbatim. The extent of each value is found by a scan per grammar rather than a pattern, so ODBC braces with }}, ADO.NET
// doubled quotes and libpq backslash escapes each read exactly, in time linear in the line.

const (
	// Where a key of a connection string may start: the start of the text, a blank, a ; or a quote. A fixed width lookbehind, as a
	// leading blank run rescanned from every position would cost time quadratic in a run of blanks
	kvBoundary = `(?<![^` + strs.SpaceClass + `;"'])`
	// Keys of a connection string other than its password, one of which a line must hold before its password key counts
	kvKeys = `host|server|data` + blank + `+source|address|addr|network` + blank + `+address|user` + blank +
		`*id|uid|user(?:name)?|database|dbname|hostaddr|initial` + blank + `+catalog|port`
)

var (
	// An Azure connection string key and its value. The key opens a segment: the start, ;, ,, the ? or & of an address, a quote or a
	// blank stands before it. With blanks around its = it counts only when the value is a base64 run of sixteen or more holding a digit,
	// so this.accountKey = x and StorageAccountKeyFromVault in source stay as written. A SharedAccessSignature value is a query string
	// itself: it runs through its sig= parameter and stops there, or at ;, ), ,, | or a backtick
	connKey = regexp2.MustCompile(pyCase(`(?<flag>(?<![^;,?&'"`+strs.SpaceClass+`])`+
		`(?:AccountKey|SharedAccessKey|(?<sas>SharedAccessSignature))`+
		`(?:=|(?>[ \t]*)=(?>[ \t]*)(?=[A-Za-z+/]*[0-9])(?=[A-Za-z0-9+/]{16,}={0,2}(?![`+pyWord+`.(]))))`+
		`(?<value>(?(sas)(?>(?:(?!sig=)(?>[^;`+strs.SpaceClass+"'\"&),`|]+)&)*)(?:sig=)?(?>[^;"+strs.SpaceClass+"'\"&),`|]*)"+
		`|[^;`+strs.SpaceClass+`'"&]+))`), regexp2.IgnoreCase)
	// Whether a text holds an Azure connection string key at all
	connGate = regexp2.MustCompile(pyCase(`AccountKey|SharedAccessKey|SharedAccessSignature`), regexp2.IgnoreCase)

	// A password key of a connection string, its = and the blanks around it
	kvPassword = regexp2.MustCompile(pyCase(kvBoundary+`(?:password|pwd)[ \t]*=[ \t]*`), regexp2.IgnoreCase)
	// Whether a text holds a password key of a connection string at all
	kvGate = regexp2.MustCompile(pyCase(`(?:password|pwd)`+blank+`*=`), regexp2.IgnoreCase)
	// A key of a connection string that is not its password, which keeps prose (the password= field), form bodies and lone flags out
	kvCompanion = regexp2.MustCompile(pyCase(kvBoundary+`(?:`+kvKeys+`)[ \t]*=`), regexp2.IgnoreCase)
	// A ; and a known field after it, which makes a line the ; grammar of ADO.NET, ODBC and JDBC. A ; alone does not, as a libpq value
	// may hold a bare ; (password=a;b dbname=x)
	kvSemicolon = regexp2.MustCompile(pyCase(`;[ \t]*(?:`+kvKeys+`|password|pwd|driver|encrypt|pooling|integrated`+blank+`+security|`+
		`trusted_connection|trustservercertificate|sslmode|ssl`+blank+`+mode|timeout|connect(?:ion)?`+blank+`+timeout|application`+blank+
		`+name|search`+blank+`+path)[ \t]*=`), regexp2.IgnoreCase)
	// A str.format, f-string or C# interpolation slot: {0}, {pw}, {cfg['pw']}, {pw!r}, { get_pw() }. @ $ & # and a ! that is not a
	// !r, !s or !a conversion never stand in one but do in passwords, so {P@ssw0rd!} and {Zq7x;LmP2} are ODBC braced literals
	formatSlot = wholeOf(`\{(?>`+blank+`*)(?:[A-Za-z0-9_](?>(?:[^;{}@$&#!]|![rsa](?=(?>`+blank+`*)[:}]))*))?\}`, regexp2.None)
)

// Characters after a quote that make it close the string wrapping a connection string: the end of a line, a delimiter or an operator, as
// in '...'.format(a), "..."+suffix and '...'&& echo
const wrapperFollowers = " \t\r\n,;)]}>/.+&|"

// Whether the quote at byte j of the line closes the string that wraps the connection string rather than standing inside a value
func closesWrapper(line string, j int) bool {
	return j+1 >= len(line) || strings.IndexByte(wrapperFollowers, line[j+1]) >= 0
}

// Byte offset where the value that starts at byte i of the line ends, the scan never going back. On a ; line: an ODBC braced value to
// its first } that }} does not escape, an ADO.NET quoted value whose doubled quote escapes it, or a run to ;, a line break or a quote that
// closes the wrapping string, its trailing blanks given back so padding stays visible. On a libpq line: a quoted value, or a run to a
// blank, a line break or a closing quote, a backslash escaping any character in both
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

// The line with the value of each password key of its connection string masked, when the line also holds a companion key. Kept as
// written: an empty value, a libpq key with a blank after its = but none before (the pwd= flag is prose), and in code a template,
// Password={0} or ${DB_PASS}, unless another password key stands inside it. A key inside a value already read is never read again, so
// a line is scanned once
func kvLine(line string, code bool) string {
	if !hit(kvGate, line) || !hit(kvCompanion, line) {
		return line
	}
	semicolon := hit(kvSemicolon, line)
	// Every password key of the line, its byte span and the byte offset of its =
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
		// After the prose check, so the pwd= password=x still masks x
		scanned = vend
		bare := strings.Trim(value, `"'`)
		// The next key is the first one at or past the value's start; one whose = lies inside the value stands inside it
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

// Text with the password of each keyword and value connection string masked, line by line, each line keeping its line break. Lines end
// where Python's splitlines ends them: \n, \r, \r\n, \v, \f, the file, group and record separators, U+0085, U+2028 and U+2029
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

// Byte offset past the line of the text that starts at byte i, its line break included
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
