package redact

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A PEM shaped key of lines 64 character base64 body lines, deterministic and no real key, and its body lines
func pemKey(label, kind string, lines int) (string, []string) {
	var blob []byte
	for i := range lines {
		sum := sha512.Sum512([]byte(fmt.Sprintf("%s%d", label, i)))
		blob = append(blob, sum[:]...)
	}
	encoded := base64.StdEncoding.EncodeToString(blob)
	var body []string
	for i := 0; i < 64*lines; i += 64 {
		body = append(body, encoded[i:i+64])
	}
	dashes := strings.Repeat("-", 5)
	return strings.Join(slices.Concat([]string{dashes + "BEGIN " + kind + dashes}, body, []string{dashes + "END " + kind + dashes}), "\n"),
		body
}

// Whether the text holds any of the lines
func holdsAny(text string, lines []string) bool {
	return slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(text, line) })
}

// A whole PEM block masks, whatever surrounds it
func TestWholeKeyBlockMasks(t *testing.T) {
	key, body := pemKey("rsa", "RSA PRIVATE KEY", 25)
	got := keyBlocks("before\n" + key + "\nafter")
	if got != "before\n"+keyMark+"\nafter" || holdsAny(got, body) {
		t.Errorf("keyBlocks gave %q", got)
	}
}

// The key pass alone and every shape pass in force, which runs it first, as the cases of a partial print are pinned through both
var keyPasses = map[string]func(string) string{
	"keyBlocks": keyBlocks,
	"Shapes":    func(text string) string { return Shapes(text, Mode{Force: true}) },
}

// A print of the head or the tail of a key file masks the body next to its lone armor line, and the armor line becomes the mark; a public
// key's body and a hex digest after a lone BEGIN line keep
func TestPartialKeyPrintMasksTheBody(t *testing.T) {
	key, body := pemKey("ssh", "OPENSSH PRIVATE KEY", 6)
	lines := strings.Split(key, "\n")
	prose := strings.Replace(lines[0], "OPENSSH PRIVATE", "PUBLIC", 1) + "\n" + body[0] + "\n"
	sum := sha256.Sum256([]byte("doc"))
	digest := hex.EncodeToString(sum[:])
	for name, pass := range keyPasses {
		for _, shown := range []string{strings.Join(lines[:4], "\n") + "\n", strings.Join(lines[len(lines)-4:], "\n") + "\n"} {
			got := pass(shown)
			if holdsAny(got, body) || !strings.Contains(got, keyMark) {
				t.Errorf("%s(%q) = %q", name, shown, got)
			}
		}
		if got := pass(prose); got != prose {
			t.Errorf("%s changed a public key's body: %q", name, got)
		}
		if got := pass(lines[0] + "\n" + digest + "\n"); !strings.Contains(got, digest) {
			t.Errorf("%s masked a hex digest after a BEGIN line: %q", name, got)
		}
	}
}

// A key whose body ends on a short line, QFBgc= or a bare ==, masks it with the run in a tail and a head print; a print with no body run
// keeps, and a status line after a head print is output, kept. The partial key pass alone and every shape pass in force give the same
func TestPartialKeyShortLastLine(t *testing.T) {
	key, body := pemKey("ssh", "OPENSSH PRIVATE KEY", 6)
	passes := map[string]func(string) string{"partialKeys": partialKeys, "Shapes": keyPasses["Shapes"]}
	for _, trailer := range []string{"QFBgc=", "=="} {
		lines := strings.Split(key, "\n")
		lines = slices.Insert(lines, len(lines)-1, trailer)
		for name, pass := range passes {
			for _, shown := range [][]string{lines[len(lines)-5:], lines[:len(lines)-1]} {
				got := pass(strings.Join(shown, "\n") + "\n")
				for _, line := range strings.Split(got, "\n") {
					if slices.Contains(body, line) || line == trailer {
						t.Errorf("%s kept %q of %q", name, line, got)
					}
				}
			}
			for _, kept := range []string{"key file:\ndone\n" + lines[len(lines)-1] + "\n", lines[0] + "\nnote\n"} {
				if got := pass(kept); got != kept {
					t.Errorf("%s(%q) = %q", name, kept, got)
				}
			}
			for _, status := range []string{"0", "done"} {
				got := strings.Split(strings.TrimSuffix(pass(strings.Join(append(slices.Clone(lines[:3]), status), "\n")+"\n"), "\n"), "\n")
				if got[len(got)-1] != status {
					t.Errorf("%s dropped the status line %q, leaving %q", name, status, got)
				}
			}
		}
	}
}

// A body line that holds a token prefix does not end the run, as every shape pass runs the key pass before the token passes
func TestPartialKeyBodyWithATokenPrefix(t *testing.T) {
	key, _ := pemKey("ssh", "OPENSSH PRIVATE KEY", 6)
	lines := strings.Split(key, "\n")
	lines[len(lines)-2] = "gAAAA" + strings.Repeat("Y2Nj", 14) + "AQI="
	got := Shapes(strings.Join(lines[len(lines)-5:], "\n")+"\n", Mode{Force: true})
	for _, line := range lines[1 : len(lines)-1] {
		if strings.Contains(got, line[8:16]) {
			t.Errorf("a body line showed through: %q", got)
		}
	}
}

// PGP, PuTTY, age and base64 PEM keys mask on every surface: every shape pass in force, the egress scrub and a command's output
func TestKeyFormatsMaskOnEverySurface(t *testing.T) {
	surfaces := func(text, command string) map[string]string {
		return map[string]string{
			"Shapes": Shapes(text, Mode{Force: true}), "Egress": Egress("", text, false, false),
			"Command": Command("", text, command, Mode{}, nil),
		}
	}
	for material, body := range map[string]string{
		"-----BEGIN PGP PRIVATE KEY BLOCK-----\n\nlQOYBF4kMaterialAAAABBBBCCCCDDDD\n-----END PGP PRIVATE KEY BLOCK-----": "lQOYBF4kMaterialAAAABBBBCCCCDDDD",
		"PuTTY-User-Key-File-3: ssh-rsa\nEncryption: none\nPrivate-Lines: 1\nAAAAB3NzaC1yc2ElQOYBF4kMaterialAAAABBBB\n":  "lQOYBF4kMaterialAAAABBBB",
		"AGE-SECRET-KEY-1LQOYBF4KMATERIALAAAABBBBCCCCDDDD":                                                               "LQOYBF4KMATERIALAAAABBBBCCCCDDDD",
	} {
		for surface, got := range surfaces(material, "cat ~/.ssh/id_rsa") {
			if strings.Contains(got, body) || !strings.Contains(got, keyMark) {
				t.Errorf("%s(%q) = %q", surface, material, got)
			}
		}
	}
	blob := "LS0tLS1CRUdJTiBSU0EgUFJJVkFURSBLRVktLS0tLQpNSUlFcEFJQkFBS0NBUUVB" + "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo="
	for _, text := range []string{
		`"client-key-data": "` + blob + `"`, "client-key-data: " + blob, "kubectl config view --raw | grep key-data " + blob,
	} {
		for surface, got := range surfaces(text, "cat kubeconfig") {
			if strings.Contains(got, blob) {
				t.Errorf("%s(%q) = %q", surface, text, got)
			}
		}
	}
}

// Lines end in CRLF in a key a Windows tool printed, and the run still masks with its carriage returns
func TestPartialKeyWithCarriageReturns(t *testing.T) {
	key, body := pemKey("crlf", "EC PRIVATE KEY", 3)
	lines := strings.Split(key, "\n")
	shown := strings.Join(lines[:3], "\r\n") + "\r\n"
	if got := partialKeys(shown); holdsAny(got, body) || !strings.HasPrefix(got, keyMark) {
		t.Errorf("partialKeys(%q) = %q", shown, got)
	}
}

// PGP, PuTTY and age keys mask; PuTTY keeps its Private-Lines header and line ending, in a file read's gutter and in JSON escaped text too
func TestNonPEMKeysMask(t *testing.T) {
	for material, body := range map[string]string{
		"-----BEGIN PGP PRIVATE KEY BLOCK-----\n\nlQOYBF4kMaterialAAAABBBBCCCCDDDD\n-----END PGP PRIVATE KEY BLOCK-----":    "lQOYBF4kMaterialAAAABBBBCCCCDDDD",
		"PuTTY-User-Key-File-3: ssh-rsa\nEncryption: none\nPrivate-Lines: 1\nAAAAB3NzaC1yc2ElQOYBF4kMaterialAAAABBBB\n":     "lQOYBF4kMaterialAAAABBBB",
		"AGE-SECRET-KEY-1LQOYBF4KMATERIALAAAABBBBCCCCDDDD":                                                                  "LQOYBF4KMATERIALAAAABBBBCCCCDDDD",
		"Private-Lines: 2\r\n  4|AAAAB3NzaC1yc2ElQOYBF4kMaterial\r\n  5|AAAAB3NzaC1yc2ElQOYBF4kMoreLines\r\nPrivate-MAC: x": "MoreLines",
		`{"ppk": "Private-Lines: 1\nAAAAB3NzaC1yc2ElQOYBF4kMaterialAAAABBBB\nPrivate-MAC: abc"}`:                            "MaterialAAAABBBB",
	} {
		got := keyBlocks(material)
		if strings.Contains(got, body) || !strings.Contains(got, keyMark) {
			t.Errorf("keyBlocks(%q) = %q", material, got)
		}
	}
	ppk := "Encryption: none\nPrivate-Lines: 1\nAAAAB3NzaC1yc2ElQOYBF4kMaterialAAAABBBB\nPrivate-MAC: abc"
	if got, want := keyBlocks(ppk), "Encryption: none\nPrivate-Lines: 1\n"+keyMark+"\nPrivate-MAC: abc"; got != want {
		t.Errorf("keyBlocks(%q) = %q, not %q", ppk, got, want)
	}
	if got := keyBlocks("x-Private-Lines: 1\nAAAAB3NzaC1yc2ElQOYBF4kMaterialAAAABBBB\n"); strings.Contains(got, keyMark) {
		t.Errorf("a header glued to a word masked: %q", got)
	}
}

// A base64 PEM private key masks in JSON, YAML and a command line; base64 of anything else keeps
func TestBase64PEMKeyMasks(t *testing.T) {
	blob := "LS0tLS1CRUdJTiBSU0EgUFJJVkFURSBLRVktLS0tLQpNSUlFcEFJQkFBS0NBUUVB" + "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo="
	for _, text := range []string{
		`"client-key-data": "` + blob + `"`, "client-key-data: " + blob, "kubectl config view --raw | grep key-data " + blob,
	} {
		if got := keyBlocks(text); strings.Contains(got, blob) || !strings.Contains(got, keyMark) {
			t.Errorf("keyBlocks(%q) = %q", text, got)
		}
	}
	public := base64.StdEncoding.EncodeToString([]byte("-----BEGIN PUBLIC KEY-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEA"))
	if got := keyBlocks("cert: " + public); got != "cert: "+public {
		t.Errorf("a base64 public key was masked: %q", got)
	}
}

// The lenient decoder reads a blob as Python's does: padding a whole quad ends it, stray padding and bytes outside the alphabet are
// skipped, and a blob one character past a quad is no base64
func TestPEMBlobDecoding(t *testing.T) {
	header := base64.StdEncoding.EncodeToString([]byte("-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEI"))
	for blob, want := range map[string]bool{
		header:                         true,
		strings.TrimRight(header, "="): true,
		header + "=AAAA":               true,
		header[:52] + "A":              false,
		base64.StdEncoding.EncodeToString([]byte("-----BEGIN PUBLIC KEY-----\nMIIB")): false,
		"LS0tLS1CRUdJTi" + strings.Repeat("A", 61):                                    false,
	} {
		if got := pemBlob(blob); got != want {
			t.Errorf("pemBlob(%q) = %v, not %v", blob, got, want)
		}
	}
}
