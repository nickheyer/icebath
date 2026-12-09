package redact

import (
	"strings"
	"testing"
)

// A line after a dump that holds an address: its :// does not switch the field pass off
const fieldsURLLine = "\nsee https://example.com/docs"

// The dumps of a secret record whose values mask: a type or none between the colon and the value, quoted with escapes or doubling, bare,
// in angle brackets, after a db label or a file read's gutter, with tabs around the type
var fieldsMasked = [][2]string{
	{"field password: CONCEALED = ", `"synthpass.d'X9"`},
	{"field token: STRING = ", "'synthtok123'"},
	{"field token: STRING = ", "synthtok123"},
	{"field api_key: STRING = ", `"synthkey789"`},
	{"db field token: STRING = ", `"synthtok123"`},
	{"5|      field password: CONCEALED = ", `"synthpass.d'X9"`},
	{"field token: Optional[str] = ", `"synthtok123"`},
	{"field token: STRING = ", "<Zq8x>"},
	{"field password: ", `"quoted-direct"`},
	{"  field api_key:\tSTRING\t=\t", `"synthkey789"`},
	{"field password: CONCEALED = ", `"escaped\"secret"`},
	{"field password: CONCEALED = ", "'doubled''secret'"},
}

// Each value masks with its quotes kept: the mark that keeps nothing for a secret file read, *** otherwise, and *** in the output of the
// script that prints the dump, which is read as code
func TestLabelledFieldsMaskValues(t *testing.T) {
	for _, c := range fieldsMasked {
		prefix, value := c[0], c[1]
		quote := ""
		if strings.ContainsAny(value[:1], `"'`) {
			quote = value[:1]
		}
		if got, want := labelledFields(prefix+value, nonreusable), prefix+quote+"«redacted-secret»"+quote; got != want {
			t.Errorf("labelledFields(%q, nonreusable) = %q, not %q", prefix+value, got, want)
		}
		if got, want := labelledFields(prefix+value, Ends), prefix+quote+"***"+quote; got != want {
			t.Errorf("labelledFields(%q, Ends) = %q, not %q", prefix+value, got, want)
		}
		for _, secret := range []bool{false, true} {
			want := prefix + quote + "***" + quote
			if secret {
				want = prefix + quote + "«redacted-secret»" + quote
			}
			if got := Shapes(prefix+value, Mode{Force: true, Read: secret, Secret: secret}); got != want {
				t.Errorf("Shapes(%q) with a secret file %v = %q, not %q", prefix+value, secret, got, want)
			}
		}
		want := prefix + quote + "***" + quote + fieldsURLLine
		if got := Command("", prefix+value+fieldsURLLine, "python dump.py", Mode{Force: true}, nil); got != want {
			t.Errorf("the script output %q gave %q, not %q", prefix+value+fieldsURLLine, got, want)
		}
	}
}

// Prose, a key whose secret word is part of a longer word, a dump with no value, an empty value, docs samples, templates, a
// configuration literal, a variable lookup, a short value under a key that is no credential alone, and a path stay as they are
func TestLabelledFieldsKeepSamplesAndProse(t *testing.T) {
	for _, text := range []string{
		"Secretary: J.Smith", "tokenizer: cl100k_base", "token: discussão", "author=Smith",
		"The Secretary: J.Smith signed the token: discussão", "debug: password is required",
		`Discuss field password: "not a structured dump"`,
		`field tokenizer: STRING = "cl100k_base"`,
		"field password:", "field token: STRING", "",
		`field password: CONCEALED = ""`,
		`field password: CONCEALED = "${API_KEY}"`,
		`field token: STRING = "${OPENAI_API_KEY}"`,
		`field password: CONCEALED = "{{ .Values.dbPassword }}"`,
		`field token: STRING = "true"`,
		`field token: STRING = "<your token>"`,
		`field token: STRING = <your token>`,
		`field password: CONCEALED = ${API_KEY}`,
		`field password: CONCEALED = "$DB_PASSWORD"`,
		`field password: "***"`, `field password: "${PASSWORD}"`,
		`field password: CONCEALED = "os.getenv('PASSWORD')"`,
		`field token: "CPU"`, `field token: STRING = "/home/user/token"`,
	} {
		if got := labelledFields(text, Ends); got != text {
			t.Errorf("labelledFields(%q) = %q", text, got)
		}
		for _, secret := range []bool{false, true} {
			if got := Shapes(text, Mode{Force: true, Read: secret, Secret: secret}); got != text {
				t.Errorf("Shapes(%q) with a secret file %v = %q", text, secret, got)
			}
		}
		if got := Command("", text+fieldsURLLine, "python dump.py", Mode{Force: true}, nil); got != text+fieldsURLLine {
			t.Errorf("the script output %q gave %q", text+fieldsURLLine, got)
		}
	}
}

// The colon config vocabulary names a client key's data and the qualified private, signing, encryption, master and hmac keys but not
// auth; the label is read in any case, and the runs around it are bounded
func TestLabelledFieldsVocabulary(t *testing.T) {
	for text, want := range map[string]string{
		`field client_key_data: STRING = "Zq8xR2vT9pL4"`:               `field client_key_data: STRING = "***"`,
		`field client-key-data: STRING = "Zq8xR2vT9pL4"`:               `field client-key-data: STRING = "***"`,
		`field signing-key: STRING = "abc"`:                            `field signing-key: STRING = "***"`,
		`field private_key: STRING = "abc"`:                            `field private_key: STRING = "***"`,
		`field encryption.key: STRING = "abc"`:                         `field encryption.key: STRING = "***"`,
		`field master key: STRING = "abc"`:                             `field master key: STRING = "***"`,
		`field hmac key: STRING = "abc"`:                               `field hmac key: STRING = "***"`,
		`field auth: STRING = "Zq8xR2vT9pL4"`:                          `field auth: STRING = "Zq8xR2vT9pL4"`,
		`DB FIELD Password: STRING = "x"`:                              `DB FIELD Password: STRING = "***"`,
		`field         password: STRING = "x"`:                         `field         password: STRING = "x"`,
		`field token: STRING = "abc`:                                   `field token: STRING = ***`,
		`field token: STRING = "Zq8x"`:                                 `field token: STRING = "***"`,
		`field token: STRING = "{{ secrets.T }}"`:                      `field token: STRING = "{{ secrets.T }}"`,
		`field api_token: STRING = ${API_TOKEN}`:                       `field api_token: STRING = ${API_TOKEN}`,
		"field token: STRING = \"a1\"\nfield password: CONCEALED = b2": "field token: STRING = \"***\"\nfield password: CONCEALED = ***",
		"6:field password: CONCEALED = b2":                             "6:field password: CONCEALED = ***",
		"field password: CONCEALED = b2&next=1":                        "field password: CONCEALED = ***&next=1",
		"field token STRING = synthtok123":                             "field token STRING = synthtok123",
	} {
		if got := labelledFields(text, Ends); got != want {
			t.Errorf("labelledFields(%q) = %q, not %q", text, got, want)
		}
	}
}

// Every run of a dump is bounded: 64 blanks before the label, 8 after db and after field, 64 characters on either side of the secret
// word of the key, 16 blanks after the colon and on either side of the =, a type of 64 characters, and 128 inside <...> and ${...}. One
// past a bound is no dump, or leaves a shorter bare value that masks alone
func TestLabelledFieldsLimits(t *testing.T) {
	const tail, masked = `: STRING = "Zq8x"`, `: STRING = "***"`
	blanks := func(n int) string { return strings.Repeat(" ", n) }
	letters := func(n int) string { return strings.Repeat("x", n) }
	sample128, sample129 := strings.Repeat("ab ", 42)+"ab", strings.Repeat("ab ", 43)
	variable128, variable129 := strings.Repeat("a ", 63)+"ab", strings.Repeat("a ", 64)+"b"
	for text, want := range map[string]string{
		blanks(64) + "field token" + tail:                        blanks(64) + "field token" + masked,
		blanks(65) + "field token" + tail:                        blanks(65) + "field token" + tail,
		"db" + blanks(8) + "field token" + tail:                  "db" + blanks(8) + "field token" + masked,
		"db" + blanks(9) + "field token" + tail:                  "db" + blanks(9) + "field token" + tail,
		"field" + blanks(8) + "token" + tail:                     "field" + blanks(8) + "token" + masked,
		"field " + letters(63) + "_token" + tail:                 "field " + letters(63) + "_token" + masked,
		"field " + letters(64) + "_token" + tail:                 "field " + letters(64) + "_token" + tail,
		"field token_" + letters(63) + tail:                      "field token_" + letters(63) + masked,
		"field token_" + letters(64) + tail:                      "field token_" + letters(64) + tail,
		"field token:" + blanks(16) + `STRING = "Zq8x"`:          "field token:" + blanks(16) + `STRING = "***"`,
		"field token:" + blanks(17) + `STRING = "Zq8x"`:          "field token:" + blanks(17) + `STRING = "Zq8x"`,
		"field token: STRING" + blanks(16) + `= "Zq8x"`:          "field token: STRING" + blanks(16) + `= "***"`,
		"field token: STRING" + blanks(17) + `= "Zq8x"`:          "field token: STRING" + blanks(17) + `= "Zq8x"`,
		"field token: STRING =" + blanks(16) + `"Zq8x"`:          "field token: STRING =" + blanks(16) + `"***"`,
		"field token: STRING =" + blanks(17) + `"Zq8x"`:          "field token: STRING =" + blanks(17) + `"Zq8x"`,
		"field token: S" + strings.Repeat("T", 63) + ` = "Zq8x"`: "field token: S" + strings.Repeat("T", 63) + ` = "***"`,
		"field token: S" + strings.Repeat("T", 64) + ` = "Zq8x"`: "field token: S" + strings.Repeat("T", 64) + ` = "Zq8x"`,
		"field token: STRING = <" + sample128 + ">":              "field token: STRING = <" + sample128 + ">",
		"field token: STRING = <" + sample129 + ">":              "field token: STRING = ***" + sample129[2:] + ">",
		"field token: STRING = ${" + variable128 + "}":           "field token: STRING = ${" + variable128 + "}",
		"field token: STRING = ${" + variable129 + "}":           "field token: STRING = ***" + variable129[1:] + "}",
	} {
		if got := labelledFields(text, Ends); got != want {
			t.Errorf("labelledFields(%q) = %q, not %q", text, got, want)
		}
	}
}

// A dump scans in time linear in its length: a key run of secret words far from its colon, an unterminated quote full of escapes or of
// doubled quotes, a long bare value, and a gutter before a long run of blanks
func TestLabelledFieldsScanLinear(t *testing.T) {
	long := strings.Repeat("a", 100000)
	for what, c := range map[string]struct{ text, want string }{
		"a key run of secret words far from its colon": {"field " + strings.Repeat("token", 20000) + ": x",
			"field " + strings.Repeat("token", 20000) + ": x"},
		"an unterminated quote full of escapes": {`field token: "` + strings.Repeat(`\"`, 50000),
			`field token: "` + strings.Repeat(`\"`, 50000)},
		"an unterminated quote full of doubled quotes": {"field token: '" + strings.Repeat("''", 50000),
			"field token: '" + strings.Repeat("''", 50000)},
		"a long bare value": {"field token: STRING = " + long, "field token: STRING = " + Ends(long)},
		"a gutter before a long run of blanks": {"5|" + strings.Repeat(" \t", 50000) + "field token: none",
			"5|" + strings.Repeat(" \t", 50000) + "field token: none"},
	} {
		linearRun(t, "the field pass over "+what, func() {
			if got := labelledFields(c.text, Ends); got != c.want {
				t.Errorf("the field pass over %s gave %d bytes, not %d", what, len(got), len(c.want))
			}
		})
	}
}

// The label, the key and the type are read case blind as Python reads them, so the dotless i and the dotted capital I stand for an i:
// in the field label, in the run around the secret word, in a secret word of the colon config vocabulary, and in a type
func TestLabelledFieldsPythonCaseBlindI(t *testing.T) {
	dotless, dotted := string(rune(0x131)), string(rune(0x130))
	for _, prefix := range []string{
		"f" + dotless + "eld token: STRING = ",
		"F" + dotted + "ELD TOKEN: STRING = ",
		"field kullan" + dotless + "c" + dotless + "_token: STRING = ",
		"field token: D" + dotless + "z" + dotless + " = ",
		"field cl" + dotless + "ent_key_data: STRING = ",
		"field s" + dotted + "gn" + dotted + "ng_key: STRING = ",
	} {
		if got, want := labelledFields(prefix+`"Zq8x"`, Ends), prefix+`"***"`; got != want {
			t.Errorf("labelledFields(%q) = %q, not %q", prefix+`"Zq8x"`, got, want)
		}
	}
}
