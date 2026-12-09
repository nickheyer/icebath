package redact

import (
	"strings"
	"testing"
)

// A database address's query password masks in every scheme and form: jdbc:, +driver, mongodb+srv, passwd, sslpassword, PWD in any
// case, each of two passwords, after an earlier value holding a quote, and in a scheme written with a dotless or dotted i, which
// Python's case folding reads as an i. The pass alone and every shape pass in their order give the same text
func TestDsnQueryPasswordMasks(t *testing.T) {
	dotless, dotted := string(rune(0x131)), string(rune(0x130))
	for text, want := range map[string]string{
		"postgresql://db:5432/app?user=app&password=Zq7x9LmP2kk":             "postgresql://db:5432/app?user=app&password=***",
		"jdbc:postgresql://db/app?password=Zq7x9LmP2kk&sslmode=require":      "jdbc:postgresql://db/app?password=***&sslmode=require",
		"jdbc:mysql://db:3306/app?user=app&password=Zq7x9LmP2kk&useSSL=true": "jdbc:mysql://db:3306/app?user=app&password=***&useSSL=true",
		"url = 'jdbc:mariadb://db/app?user=app&PWD=Zq7x9LmP2kk'":             "url = 'jdbc:mariadb://db/app?user=app&PWD=***'",
		"postgresql+psycopg2://db/app?user=app&password=Zq7x9LmP2kk":         "postgresql+psycopg2://db/app?user=app&password=***",
		"mongodb+srv://cluster.example.net/app?password=Zq7x9LmP2kk":         "mongodb+srv://cluster.example.net/app?password=***",
		"mysql://db/app?user=app&passwd=Zq7x9LmP2kk":                         "mysql://db/app?user=app&passwd=***",
		"postgresql://db/app?sslmode=verify-full&sslpassword=Zq7x9LmP2kk":    "postgresql://db/app?sslmode=verify-full&sslpassword=***",
		"mysql://db/app?password=first1&password=second2":                    "mysql://db/app?password=***&password=***",
		"postgresql://db/app?application_name=O'Reilly&password=Zq7x9LmP2kk": "postgresql://db/app?application_name=O'Reilly&password=***",
		"POSTGRESQL://db/app?PASSWORD=Zq7x9LmP2kk":                           "POSTGRESQL://db/app?PASSWORD=***",
		"rediss://h/0?password=Zq7x9LmP2kk amqps://h/vh?pwd=Zq7x9LmP2kk":     "rediss://h/0?password=*** amqps://h/vh?pwd=***",
		"jdbc:MAR" + dotted + "ADB://db/app?PWD=Zq7x9LmP2kk":                 "jdbc:MAR" + dotted + "ADB://db/app?PWD=***",
		"mar" + dotless + "adb://db/app?pwd=Zq7x9LmP2kk":                     "mar" + dotless + "adb://db/app?pwd=***",
		"mysql+dr" + dotless + "ver://db/app?pwd=Zq7x9LmP2kk":                "mysql+dr" + dotless + "ver://db/app?pwd=***",
	} {
		if got := dsnQueries(text); got != want {
			t.Errorf("dsnQueries(%q) = %q, not %q", text, got, want)
		}
		if got := Shapes(text, Mode{}); got != want {
			t.Errorf("Shapes(%q) = %q, not %q", text, got, want)
		}
	}
}

// What is no secret passes: a reference, an empty value, a key that only starts with password, a query without one, a web address's
// query, a web address after a database one in compact JSON or autolinks, and templates a blank or quote cuts short; every shape pass
// keeps them too
func TestDsnQueryNonSecretsPass(t *testing.T) {
	for _, text := range []string{
		"postgresql://db/app?user=app&password=${DB_PASSWORD}",
		"postgresql://db/app?user=app&password=",
		"postgresql://db/app?user=app&passwordless=1",
		"postgresql://db/app?sslmode=require",
		"https://example.com/login?user=app&password=Zq7x9LmP2kk",
		`{"db":"postgresql://h/app?sslmode=require","login":"https://example.com/login?password=Zq7x9LmP2kk"}`,
		"<postgresql://h/app?sslmode=require><https://example.com/login?password=Zq7x9LmP2kk>",
		"postgresql://db/app?password={{ .Values.db.password }}",
		"postgres://localhost/test?password=${{ secrets.PG_PASSWORD }}",
		`f"postgresql://h/app?password={cfg['pw']}"`,
	} {
		if got := dsnQueries(text); got != text {
			t.Errorf("dsnQueries(%q) = %q", text, got)
		}
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) = %q", text, got)
		}
	}
}

// A ; is password data, as these schemes join parameters with &: what follows one masks with the password, failing closed
func TestDsnSemicolonIsPasswordData(t *testing.T) {
	for text, want := range map[string]string{
		"postgresql://db/app?password=Zq7x9;LmP2kk&sslmode=require":   "postgresql://db/app?password=***&sslmode=require",
		"postgresql://db/app?password=Zq7x9;a=LmP2kk&sslmode=require": "postgresql://db/app?password=***&sslmode=require",
		"mysql://db/app?password=Zq7x9LmP2kk;sslmode=require":         "mysql://db/app?password=***",
		"postgresql://db/app?user=u;password=Zq7x9LmP2kk":             "postgresql://db/app?user=u;password=***",
	} {
		if got := dsnQueries(text); got != want {
			t.Errorf("dsnQueries(%q) = %q, not %q", text, got, want)
		}
		if got := Shapes(text, Mode{}); got != want {
			t.Errorf("Shapes(%q) = %q, not %q", text, got, want)
		}
	}
}

// A template first value ends at a ;key= sibling, judged on its own; a docs sample followed by ; data is no template, in every scheme and
// inside a JSON string, through the pass alone and through every shape pass
func TestDsnTemplateSiblings(t *testing.T) {
	schemes := []string{"postgresql://u@h/db", "postgres://h:5432/db", "mysql://h/db", "mariadb://h/db", "mongodb://h1,h2/db",
		"mongodb+srv://c.x.net/db", "redis://h:6379/0", "rediss://h/0", "amqps://h/vh", "postgresql+psycopg2://h/db",
		"jdbc:postgresql://h/db", "jdbc:mysql://h/db"}
	cases := map[string]string{
		"?password={x};password=Zq7x9LmP2kk":    "?password={x};password=***",
		"?password=${PG};password=Zq7x9LmP2kk":  "?password=${PG};password=***",
		"?pwd=${X};sslpassword=Zq7x9LmP2kk":     "?pwd=${X};sslpassword=***",
		"?password=PASSWORD;Zq7x9LmP2kk":        "?password=***",
		"?password={pw};Zq7x9LmP2kk":            "?password=***",
		"?password=${PG};sslmode=require":       "?password=${PG};sslmode=require",
		"?password=%DB_PASSWORD%;password=Zq7x": "?password=%DB_PASSWORD%;password=***",
	}
	for _, scheme := range schemes {
		for query, want := range cases {
			for _, text := range []string{scheme + query, `"url": "` + scheme + query + `"`} {
				expected := strings.Replace(text, query, want, 1)
				if got := dsnQueries(text); got != expected {
					t.Errorf("dsnQueries(%q) = %q, not %q", text, got, expected)
				}
				if got := Shapes(text, Mode{}); got != expected {
					t.Errorf("Shapes(%q) = %q, not %q", text, got, expected)
				}
			}
		}
	}
}

// A sample password is a template, a docs sample or a field name, case folded; a real password that starts like one is none
func TestSamplePasswords(t *testing.T) {
	for password, want := range map[string]bool{
		"{pw}": true, "{{ pw }}": true, "<password>": true, "<DB PASSWORD>": true, "${REDIS_PASSWORD}": true, "$REDIS_PASSWORD": true,
		"%PW%": true, "password": true, "PASSWORD": true, "Token": true, "pwd": true,
		"$ecretPassw0rd": false, "<Zq8xLmP2>": false, "<Mixed Case>": false, "hunter2": false, "{pw": false, "${lower}": false,
	} {
		if got := sample(password); got != want {
			t.Errorf("sample(%q) = %v, not %v", password, got, want)
		}
	}
	if !template("${{ secrets.PG }}") || !template("{cfg['pw']") || template("Zq7x9LmP2kk") || template("") {
		t.Errorf("template misread a value")
	}
}

// A chain of template siblings and a run of database schemes with no query both scan in time linear in the text, the pass alone and every
// shape pass in force
func TestDsnScansLinear(t *testing.T) {
	text := "postgresql://h/db?password=" + strings.Repeat("${PG};password=", 30000) + "Zq7x9LmP2kk"
	linearRun(t, "the scan of a chain of 30,000 template siblings", func() {
		if got := dsnQueries(text); !strings.HasSuffix(got, ";password=***") {
			t.Errorf("the last sibling of the chain kept its value: %q", got[len(got)-40:])
		}
	})
	linearRun(t, "the shape passes over a chain of 30,000 template siblings", func() {
		if got := Shapes(text, Mode{Force: true}); !strings.HasSuffix(got, ";password=***") {
			t.Errorf("the shape passes left the last sibling of the chain its value: %q", got[len(got)-40:])
		}
	})
	repeated := strings.Repeat("postgresql://h/", 20000)
	linearRun(t, "the scan of 20,000 addresses with no query", func() {
		if dsnQueries(repeated) != repeated {
			t.Errorf("a run of addresses with no query changed")
		}
	})
	linearRun(t, "the shape passes over 20,000 addresses with no query", func() {
		Shapes(repeated, Mode{Force: true})
	})
}
