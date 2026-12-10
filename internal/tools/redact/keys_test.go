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

// pemKey builds a synthetic deterministic PEM block with 64-character base64 body lines.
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

// holdsAny reports whether text contains any of the given lines.
func holdsAny(text string, lines []string) bool {
	return slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(text, line) })
}

// Complete PEM blocks are masked while preserving surrounding lines.
func TestWholeKeyBlockMasks(t *testing.T) {
	key, body := pemKey("rsa", "RSA PRIVATE KEY", 25)
	got := keyBlocks("before\n" + key + "\nafter")
	if got != "before\n"+keyMark+"\nafter" || holdsAny(got, body) {
		t.Errorf("keyBlocks gave %q", got)
	}
}

// Test both keyBlocks directly and Shapes in Force mode to verify pass ordering.
var keyPasses = map[string]func(string) string{
	"keyBlocks": keyBlocks,
	"Shapes":    func(text string) string { return Shapes(text, Mode{Force: true}) },
}

// Head or tail prints of a private key mask adjacent body lines, while public keys and hex digests remain intact.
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
			t.Errorf("%s masked hex digest after BEGIN line: %q", name, got)
		}
	}
}

// Short trailing PEM lines (e.g., QFBgc= or ==) are masked with the body,
// while unpaired headers without body lines and trailing status lines are preserved.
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
						t.Errorf("%s leaked %q in %q", name, line, got)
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

// Body lines starting with a token prefix do not interrupt partial key masking because keyBlocks runs before prefixPass.
func TestPartialKeyBodyWithATokenPrefix(t *testing.T) {
	key, _ := pemKey("ssh", "OPENSSH PRIVATE KEY", 6)
	lines := strings.Split(key, "\n")
	lines[len(lines)-2] = "gAAAA" + strings.Repeat("Y2Nj", 14) + "AQI="
	got := Shapes(strings.Join(lines[len(lines)-5:], "\n")+"\n", Mode{Force: true})
	for _, line := range lines[1 : len(lines)-1] {
		if strings.Contains(got, line[8:16]) {
			t.Errorf("body line leaked in %q", got)
		}
	}
}

// PGP, PuTTY, age, and base64 PEM keys are masked across Shapes, Egress, and Command.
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

// Partial PEM keys with CRLF line endings mask properly.
func TestPartialKeyWithCarriageReturns(t *testing.T) {
	key, body := pemKey("crlf", "EC PRIVATE KEY", 3)
	lines := strings.Split(key, "\n")
	shown := strings.Join(lines[:3], "\r\n") + "\r\n"
	if got := partialKeys(shown); holdsAny(got, body) || !strings.HasPrefix(got, keyMark) {
		t.Errorf("partialKeys(%q) = %q", shown, got)
	}
}

// PGP, PuTTY, and age keys mask while preserving PuTTY headers, line endings, gutters, and JSON escaping.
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
		t.Errorf("word-prefixed Private-Lines header was masked: %q", got)
	}
}

// Base64-encoded PEM private keys mask in JSON, YAML, and CLI commands, while public keys stay intact.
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
		t.Errorf("base64 public key was masked: %q", got)
	}
}

// Lenient base64 decoder ends at quad-completing padding, skips stray padding/non-alphabet bytes,
// and rejects lengths with 1 trailing character (mod 4 == 1).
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
