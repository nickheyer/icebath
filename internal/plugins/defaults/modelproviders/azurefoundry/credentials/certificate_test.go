package credentials

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
)

// TestACertificateIsTakenAsItsContentsOrItsPath verifies that the certificate of a service principal sign-in is asked for as a file: a
// PEM file pasted as its contents is kept in the profile's keys folder, readable by its user alone, for the account to name as it names a
// path, a sign-in that saves nothing leaves no kept file behind, and a path is taken as it is.
func TestACertificateIsTakenAsItsContentsOrItsPath(t *testing.T) {
	authority := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
	}))
	t.Cleanup(authority.Close)
	roots := written(t, "roots.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.Certificate().Raw})))
	values := map[string]string{"AZURE_AUTHORITY_HOST": authority.URL, "SSL_CERT_FILE": roots}
	file := certified(t)
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// sign runs a service principal sign-in with certificate given to its file question and save to the question whether to save
	// settings no token came back for, and returns what it signed and the file question it asked.
	sign := func(folder, certificate, save string) (credentials.Signed, string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var asked string
		p := &credentials.Prompter{Ctx: ctx, Out: io.Discard, Folder: folder, Settings: map[string]string{},
			Env: func(name string) string { return values[name] },
			File: func(label string) (string, bool) {
				asked = label
				return certificate, true
			},
			Ask: func(label string, _ bool) (string, bool) {
				switch {
				case strings.HasPrefix(label, "Tenant ID"):
					return "adfs", true
				case strings.HasPrefix(label, "Client ID"):
					return "client-a", true
				case strings.HasPrefix(label, "Client secret"), strings.HasPrefix(label, "Certificate password"):
					return "", true
				case strings.HasPrefix(label, "Save these Entra ID settings anyway"):
					return save, true
				}
				t.Errorf("the sign-in asked %q", label)
				return "", false
			}}
		signed, err := signInEntra(p)
		return signed, asked, err
	}

	folder := t.TempDir()
	signed, asked, err := sign(folder, "\n"+string(raw), "y")
	if err != nil {
		t.Fatalf("a pasted certificate gave %v", err)
	}
	if !strings.Contains(asked, "contents") || !strings.Contains(asked, "path on the computer icebath runs on") {
		t.Errorf("the sign-in asked %q, want it to take the file's contents or a path", asked)
	}
	kept, _ := signed.Fields[azurefoundryconfig.CertificatePath].(string)
	if !credentials.Kept(folder, kept) || filepath.Ext(kept) != ".pem" {
		t.Fatalf("a pasted certificate signed %v, want the account to name a file kept in %s", signed.Fields, filepath.Join(folder,
			credentials.Keys))
	}
	if got, err := os.ReadFile(kept); err != nil || strings.TrimSpace(string(got)) != strings.TrimSpace(string(raw)) {
		t.Errorf("the kept certificate holds %q (%v), want the pasted file", got, err)
	}
	if info, err := os.Stat(kept); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("the kept certificate is %v (%v), want it readable by its user alone", info, err)
	}

	unsaved := t.TempDir()
	if _, _, err := sign(unsaved, string(raw), "n"); !credentials.Cancelled(err) {
		t.Fatalf("declining to save gave %v, want the sign-in cancelled", err)
	}
	if left, _ := os.ReadDir(filepath.Join(unsaved, credentials.Keys)); len(left) != 0 {
		t.Errorf("a sign-in that saved nothing left %d kept files behind", len(left))
	}

	other := t.TempDir()
	if signed, _, err = sign(other, file, "y"); err != nil {
		t.Fatalf("a certificate path gave %v", err)
	}
	if named, _ := signed.Fields[azurefoundryconfig.CertificatePath].(string); named != file {
		t.Errorf("a certificate path signed the account with %q, want %q", named, file)
	}
	if _, err := os.Stat(filepath.Join(other, credentials.Keys)); !os.IsNotExist(err) {
		t.Errorf("a certificate path kept a file in the keys folder (%v)", err)
	}
}

// TestAPFXFileInBase64IsKeptAsAPFXFile verifies that a certificate answer holding a PFX file in base64, with or without line breaks, is
// kept as that PFX file, and that a short or non-DER answer is not taken for one.
func TestAPFXFileInBase64IsKeptAsAPFXFile(t *testing.T) {
	block, _ := pem.Decode([]byte(readFile(t, certified(t))))
	if block == nil {
		t.Fatal("the generated certificate has no PEM block")
	}
	der := block.Bytes
	folder := t.TempDir()
	p := &credentials.Prompter{Ctx: context.Background(), Out: io.Discard, Folder: folder}
	encoded := base64.StdEncoding.EncodeToString(der)
	wrapped := encoded[:64] + "\n" + encoded[64:]
	for _, answer := range []string{encoded, wrapped} {
		path, err := certificateFile(p, answer)
		if err != nil {
			t.Fatalf("certificateFile(base64) = %v", err)
		}
		if !credentials.Kept(folder, path) || filepath.Ext(path) != ".pfx" {
			t.Fatalf("a PFX file in base64 was taken as %q, want a PFX file kept in %s", path, filepath.Join(folder, credentials.Keys))
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, der) {
			t.Errorf("the kept PFX file holds %d bytes (%v), want the %d decoded", len(got), err, len(der))
		}
	}
	for _, text := range []string{"Y2VydA==", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x31}, 200)), "certs/client"} {
		if _, ok := pasted(text); ok {
			t.Errorf("pasted(%q) took it for a PFX file", text)
		}
	}
	if _, err := certificateFile(p, ""); err == nil {
		t.Error("an empty certificate answer was taken")
	}
}

// readFile returns the contents of the file at path.
func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
