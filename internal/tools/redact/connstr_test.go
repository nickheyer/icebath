package redact

import (
	"strings"
	"testing"
)

// The password of a keyword and value connection string is masked in both grammars, ODBC braces, ADO.NET quotes and libpq conninfo,
// the keys and the rest of the string kept
func TestKvStringsMaskPasswords(t *testing.T) {
	const (
		lineSeparator = string(rune(0x2028))
		fileSeparator = string(rune(0x1c))
	)
	for text, want := range map[string]string{
		"Host=db;Username=app;Password=s3cretpw;Database=x":                "Host=db;Username=app;Password=***;Database=x",
		"Server=db;UID=app;PWD={Zq7x;LmP2};Database=core":                  "Server=db;UID=app;PWD={***};Database=core",
		"Server=db;UID=app;PWD={a}}b;c};Database=core":                     "Server=db;UID=app;PWD={***};Database=core",
		`Server=db;User Id=sa;Password="it""s;x";Database=x`:               `Server=db;User Id=sa;Password="***";Database=x`,
		`psql "host=db user=app password=s3cretpw dbname=x"`:               `psql "host=db user=app password=*** dbname=x"`,
		`host=db user=app password='it\'s secret' dbname=x`:                `host=db user=app password='***' dbname=x`,
		`host=db user=app password=a\ b dbname=x`:                          `host=db user=app password=*** dbname=x`,
		"host=db user=app password = s3cretpw dbname=x":                    "host=db user=app password = *** dbname=x",
		"Server=db;Password=s3cretpw  ;Database=x":                         "Server=db;Password=***  ;Database=x",
		"Server=db;User Id=sa;Password=it's-s3cretpw;Database=x":           "Server=db;User Id=sa;Password=***;Database=x",
		`Server=db;User Id=sa;Password=ab"s3cretpw;Database=x`:             "Server=db;User Id=sa;Password=***;Database=x",
		"host=db user=app password=ab's3cretpw dbname=x":                   "host=db user=app password=*** dbname=x",
		"conn = 'Server=db;User Id=sa;Password=s3cretpw'":                  "conn = 'Server=db;User Id=sa;Password=***'",
		`{"Default": "Server=db;User Id=sa;Password=s3cretpw"}`:            `{"Default": "Server=db;User Id=sa;Password=***"}`,
		`psql "host=db user=app password=s3cretpw"`:                        `psql "host=db user=app password=***"`,
		"c = 'Server=db;User Id=sa;Password=s3cretpw'.format(a)":           "c = 'Server=db;User Id=sa;Password=***'.format(a)",
		`c = "Server=db;User Id=sa;Password=s3cretpw"+suffix`:              `c = "Server=db;User Id=sa;Password=***"+suffix`,
		"psql 'host=db user=app password=s3cretpw'&& echo ok":              "psql 'host=db user=app password=***'&& echo ok",
		"the pwd= password=s3cretpw host=db":                               "the pwd= password=*** host=db",
		"host=db user=app password=one\nhost=db user=app password=two\r\n": "host=db user=app password=***\nhost=db user=app password=***\r\n",
		// Each line ends at its separator, and a value runs through every character but its own stops, so the separator goes with it
		"Server=db;Password=a" + lineSeparator + "host=db password=b" + fileSeparator + "Password=c": "Server=db;Password=***host=db " +
			"password=***Password=c",
	} {
		if got := kvStrings(text, false); got != want {
			t.Errorf("kvStrings(%q) = %q, not %q", text, got, want)
		}
	}
}

// A connection string password masked through the shapes, as a tool result, a terminal read and a file read show it
func TestConnectionStringsThroughShapes(t *testing.T) {
	for text, secret := range map[string]string{
		"Host=db;Username=app;Password=s3cretpw;Database=x":  "s3cretpw",
		"Server=db;UID=app;PWD={Zq7x;LmP2};Database=core":    "Zq7x;LmP2",
		`psql "host=db user=app password=s3cretpw dbname=x"`: "s3cretpw",
		"PGPASSWORD=s3cretpw psql -h db":                     "s3cretpw",
		"MYSQL_PWD=s3cretpw":                                 "s3cretpw",
		"SSHPASS=s3cretpw sshpass -e ssh host":               "s3cretpw",
	} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}} {
			if got := Shapes(text, m); strings.Contains(got, secret) {
				t.Errorf("Shapes(%q, %+v) = %q", text, m, got)
			}
		}
	}
	for text, want := range map[string]string{
		"Server=db;User Id=sa;Password=it's-s3cretpw;Database=x": "Server=db;User Id=sa;Password=***;Database=x",
		`Server=db;User Id=sa;Password=ab"s3cretpw;Database=x`:   "Server=db;User Id=sa;Password=***;Database=x",
		"host=db user=app password=ab's3cretpw dbname=x":         "host=db user=app password=*** dbname=x",
		"conn = 'Server=db;User Id=sa;Password=s3cretpw'":        "conn = 'Server=db;User Id=sa;Password=***'",
		`{"Default": "Server=db;User Id=sa;Password=s3cretpw"}`:  `{"Default": "Server=db;User Id=sa;Password=***"}`,
		`psql "host=db user=app password=s3cretpw"`:              `psql "host=db user=app password=***"`,
		"c = 'Server=db;User Id=sa;Password=s3cretpw'.format(a)": "c = 'Server=db;User Id=sa;Password=***'.format(a)",
		`c = "Server=db;User Id=sa;Password=s3cretpw"+suffix`:    `c = "Server=db;User Id=sa;Password=***"+suffix`,
		"psql 'host=db user=app password=s3cretpw'&& echo ok":    "psql 'host=db user=app password=***'&& echo ok",
	} {
		if got := Shapes(text, Mode{Force: true}); got != want {
			t.Errorf("Shapes(%q) = %q, not %q", text, got, want)
		}
	}
	for _, text := range []string{
		"PWD=/home/app/project", "PGPASSFILE=/home/app/.pgpass", "the password= field", "the pwd= flag and host= flag",
		"host=db port=5432 dbname=x", "Data Source=db;Initial Catalog=x;Integrated Security=true",
	} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}} {
			if got := Shapes(text, m); got != text {
				t.Errorf("Shapes(%q, %+v) = %q", text, m, got)
			}
		}
	}
}

// In code a template stays, Password={0}, ${DB_PASS} and the format slots of str.format, f-strings and C#, while an ODBC braced
// literal and a template shaped value that holds another password key are masked
func TestKvStringsKeepTemplatesInCode(t *testing.T) {
	for _, slot := range []string{"{0}", "{cfg['pw']}", "{pw!r}", "{ get_pw() }", "{pw}"} {
		line := "Server=db;PWD=" + slot + ";Database=x"
		if got := kvStrings(line, true); got != line {
			t.Errorf("kvStrings(%q) in code = %q", line, got)
		}
		if got := Shapes(line, Mode{Force: true, Code: true}); got != line {
			t.Errorf("Shapes(%q) in code = %q", line, got)
		}
	}
	for line, want := range map[string]string{
		"Server=db;Password=${DB_PASS};Database=x":             "Server=db;Password=${DB_PASS};Database=x",
		"host=db user=app password={pw} dbname=x":              "host=db user=app password={pw} dbname=x",
		"host=db user=app password=${PGPASS} dbname=x":         "host=db user=app password=${PGPASS} dbname=x",
		"Server=db;UID=app;PWD={Zq7x;LmP2};Database=core":      "Server=db;UID=app;PWD={***};Database=core",
		"Server=db;UID=app;PWD={P@ssw0rd!};Database=core":      "Server=db;UID=app;PWD={***};Database=core",
		"Server=db;User Id=sa;Password=${a'Password=s3cretpw}": "Server=db;User Id=sa;Password=***",
		"host=db user=app password=${a'password=s3cretpw}":     "host=db user=app password=***",
	} {
		if got := kvStrings(line, true); got != want {
			t.Errorf("kvStrings(%q) in code = %q, not %q", line, got, want)
		}
		if got := Shapes(line, Mode{Force: true, Code: true}); strings.Contains(got, "s3cretpw") || strings.Contains(got, "Zq7x") ||
			strings.Contains(got, "ssw0rd") {
			t.Errorf("Shapes(%q) in code = %q", line, got)
		}
	}
	for _, slot := range []string{"{0}", "{cfg['pw']}", "{pw!r}", "{ get_pw() }", "{ a }", "{_x!s :>10}"} {
		if !full(formatSlot, slot) {
			t.Errorf("%q is no format slot", slot)
		}
	}
	for _, literal := range []string{"{Zq7x;LmP2}", "{P@ssw0rd!}", "{Tr0ub4dor&3}", "{a#b}", "{pw!x}", "{}x", "{{0}}"} {
		if full(formatSlot, literal) {
			t.Errorf("%q read as a format slot", literal)
		}
	}
}

// Key values that are no connection string password stay: an empty value, prose with a flag shaped word, a line with no companion key,
// and a key inside a word
func TestKvStringsKeepNonCredentials(t *testing.T) {
	for _, text := range []string{
		"the password= field",
		"the pwd= flag and host= flag",
		"host=db port=5432 dbname=x",
		"Data Source=db;Initial Catalog=x;Integrated Security=true",
		"Server=db;Password=;Database=x",
		"password=s3cretpw",
		"host=db mypassword=s3cretpw",
		"PWD=/home/app/project",
	} {
		if got := kvStrings(text, false); got != text {
			t.Errorf("kvStrings(%q) = %q", text, got)
		}
	}
}

// The Azure keys: AccountKey and SharedAccessKey values masked with their keys kept, a shared access signature stopping after its sig=,
// and source code that only names such a key left alone
func TestConnectionKeys(t *testing.T) {
	secret := "Zq8xR2vT9pL4mN7kQwErTyUi0=="
	for text, value := range map[string]string{
		"DefaultEndpointsProtocol=https;AccountName=acct;AccountKey=" + secret + ";EndpointSuffix=core.windows.net": secret,
		"Endpoint=sb://ns.servicebus.windows.net/;SharedAccessKey=" + secret:                                        secret,
		"AccountKey = Zq8xR2vT9pL4mN7k":                                           "Zq8xR2vT9pL4mN7k",
		"[x](https://a/c?SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k) and": "sv=2020&sig=Zq8xR2vT9pL4mN7k",
		"a,SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k,col2":               "sv=2020&sig=Zq8xR2vT9pL4mN7k",
		"https://a/c?SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k&foo=bar":  "sv=2020&sig=Zq8xR2vT9pL4mN7k",
	} {
		m, _ := connKey.FindStringMatch(text)
		if m == nil {
			t.Errorf("connKey found nothing in %q", text)
			continue
		}
		if got, _, _ := group(m, "value"); got != value {
			t.Errorf("connKey took %q of %q as the value, not %q", got, text, value)
		}
		if !hit(connGate, text) {
			t.Errorf("connGate missed %q", text)
		}
	}
	for _, text := range []string{
		"this.accountKey = x", "dt.PrimaryKey = new Key()", "var creds = new Creds { AccountKey = settings.StorageAccountKey };",
		"StorageAccountKeyFromVault", "AccountKey = config.Key", "MyAccountKey=abc",
	} {
		if m, _ := connKey.FindStringMatch(text); m != nil {
			t.Errorf("connKey took %q in %q", m.String(), text)
		}
	}
	for text, kept := range map[string]string{
		"[x](https://a/c?SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k) and": ") and",
		"a,SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k,col2":               ",col2",
		"https://a/c?SharedAccessSignature=sv=2020&sig=Zq8xR2vT9pL4mN7k&foo=bar":  "&foo=bar",
	} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true}} {
			if got := Shapes(text, m); strings.Contains(got, "Zq8xR2vT9pL4mN7k") || !strings.Contains(got, kept) {
				t.Errorf("Shapes(%q, %+v) = %q", text, m, got)
			}
		}
	}
	out := Shapes("DefaultEndpointsProtocol=https;AccountName=acct;AccountKey="+secret+";EndpointSuffix=core.windows.net", Mode{Force: true})
	if strings.Contains(out, secret) || !strings.Contains(out, "AccountName=acct") {
		t.Errorf("an Azure storage string came out as %q", out)
	}
}

// Lines end where Python's splitlines ends them, each keeping its line break
func TestLineEnd(t *testing.T) {
	const (
		nextLine           = string(rune(0x85))
		lineSeparator      = string(rune(0x2028))
		paragraphSeparator = string(rune(0x2029))
	)
	text := "a\nb\r\nc\rd\ve\ff\x1cg\x1dh\x1ei" + nextLine + "j" + lineSeparator + "k" + paragraphSeparator + "l"
	var lines []string
	for start := 0; start < len(text); {
		end := lineEnd(text, start)
		lines = append(lines, text[start:end])
		start = end
	}
	want := []string{"a\n", "b\r\n", "c\r", "d\v", "e\f", "f\x1c", "g\x1d", "h\x1e", "i" + nextLine, "j" + lineSeparator,
		"k" + paragraphSeparator, "l"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("the lines of %q are %q, not %q", text, lines, want)
	}
}

// A run of keys whose template shaped values reach the end of the line is scanned once, in both grammars. Upstream's line holds 6000
// keys; this one holds 24,000, so a scan that read the rest of the line again at every key would read billions of characters
func TestKvStringsScanLinear(t *testing.T) {
	for head, want := range map[string]string{
		"Server=db;User Id=sa;Password=x;": "Server=db;User Id=sa;Password=***;${'Password=***",
		"host=db user=app ":                "host=db user=app ${'password=***",
	} {
		key := "Password="
		if !strings.HasPrefix(head, "Server") {
			key = "password="
		}
		line := head + strings.Repeat("${'"+key, 24000) + "}"
		linearRun(t, "the scan of 24,000 keys after "+head, func() {
			if got := kvStrings(line, true); got != want {
				t.Errorf("kvStrings of 24,000 keys gave %q", got[:min(len(got), 120)])
			}
		})
		// Upstream times the whole terminal pass over such a line, every other pass of the shapes included
		linearRun(t, "the shapes of 24,000 keys after "+head, func() {
			if got := Shapes(line, Mode{Force: true, Code: true}); !strings.HasSuffix(got, key+"***") || strings.Contains(got, "Password=x;") {
				t.Errorf("the shapes of 24,000 keys gave %q", got[:min(len(got), 120)])
			}
		})
	}
}

// Python's IGNORECASE reads the dotted capital I and the dotless i as i: a companion key, a field after a ;, the SharedAccessSignature key,
// its sig= and a base64 run so cased read as they do in any other case
func TestConnectionStringsReadIAsPythonIgnorecase(t *testing.T) {
	dotted, dotless := string(rune(0x130)), string(rune(0x131))
	for text, want := range map[string]string{
		"U" + dotted + "D=app;PWD=s3cretpw":                                "U" + dotted + "D=app;PWD=***",
		"host=db password=a;DR" + dotted + "VER=x":                         "host=db password=***;DR" + dotted + "VER=x",
		dotted + "N" + dotted + "T" + dotted + "AL CATALOG=x;PWD=s3cretpw": dotted + "N" + dotted + "T" + dotted + "AL CATALOG=x;PWD=***",
		"host=db password=a;T" + dotless + "MEOUT=30":                      "host=db password=***;T" + dotless + "MEOUT=30",
	} {
		if got := kvStrings(text, false); got != want {
			t.Errorf("kvStrings(%q) = %q, not %q", text, got, want)
		}
		if got := Shapes(text, Mode{Force: true}); strings.Contains(got, "s3cretpw") || strings.Contains(got, "password=a;") {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
	plain := "Server=db;User Id=app;Password=Zq7x9LmP2kk;Application Name=x"
	turkish := strings.Replace(plain, "Application", "Appl"+dotted+"cation", 1)
	if got, want := Shapes(turkish, Mode{}), strings.Replace(Shapes(plain, Mode{}), "Application", "Appl"+dotted+"cation", 1); got != want ||
		strings.Contains(got, "Zq7x9LmP2kk") {
		t.Errorf("Shapes(%q) = %q, not %q", turkish, got, want)
	}
	for text, value := range map[string]string{
		"a,SharedAccessS" + dotless + "gnature=sv=2020&s" + dotless + "g=Zq8xR2vT9pL4mN7k&foo=bar": "sv=2020&s" + dotless + "g=Zq8xR2vT9pL4mN7k",
		"SHAREDACCESSS" + dotted + "GNATURE=sv=2020&S" + dotted + "G=Zq8xR2vT9pL4mN7k,col2":        "sv=2020&S" + dotted + "G=Zq8xR2vT9pL4mN7k",
		"AccountKey = Zq8x" + dotted + "R2vT9pL4mN7k":                                              "Zq8x" + dotted + "R2vT9pL4mN7k",
	} {
		m, _ := connKey.FindStringMatch(text)
		if m == nil {
			t.Errorf("connKey found nothing in %q", text)
			continue
		}
		if got, _, _ := group(m, "value"); got != value {
			t.Errorf("connKey took %q of %q as the value, not %q", got, text, value)
		}
		if !hit(connGate, text) {
			t.Errorf("connGate missed %q", text)
		}
		if got := Shapes(text, Mode{Force: true}); strings.Contains(got, "Zq8xR2vT9pL4mN7k") || strings.Contains(got, "R2vT9pL4mN7k") {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
}
