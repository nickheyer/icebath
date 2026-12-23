package credentials

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
)

// TestAServiceAccountKeyIsTakenAsItsContentsOrItsPath verifies that the Vertex AI service account key sign-in asks for a file, keeps a
// key pasted as the file's contents in the profile's keys folder, readable by its user alone, for the account to name as it names a
// path, takes a path as it is, and refuses pasted text that is no service account key without keeping anything.
func TestAServiceAccountKeyIsTakenAsItsContentsOrItsPath(t *testing.T) {
	raw, err := json.Marshal(map[string]any{"type": "service_account", "project_id": "project-a", "private_key_id": "key-1",
		"private_key": "-----BEGIN PRIVATE KEY-----\nkey-a\n-----END PRIVATE KEY-----\n", "client_email": "sa@project-a.iam.gserviceaccount.com"})
	if err != nil {
		t.Fatal(err)
	}
	// sign runs the sign-in with answer given to its file question, and returns what it signed and the question it asked.
	sign := func(folder, answer string) (credentials.Signed, string, error) {
		var asked string
		p := &credentials.Prompter{Ctx: context.Background(), Out: io.Discard, Folder: folder,
			File: func(label string) (string, bool) {
				asked = label
				return answer, true
			},
			Ask: func(label string, _ bool) (string, bool) {
				t.Errorf("the sign-in asked %q apart from its file question", label)
				return "", false
			}}
		signed, err := VertexServiceAccount.Run(p)
		return signed, asked, err
	}

	folder := t.TempDir()
	signed, asked, err := sign(folder, "\n"+string(raw)+"\n")
	if err != nil {
		t.Fatalf("a pasted key gave %v", err)
	}
	if !strings.Contains(asked, "contents") || !strings.Contains(asked, "path on the computer icebath runs on") {
		t.Errorf("the sign-in asked %q, want it to take the file's contents or a path", asked)
	}
	kept, _ := signed.Fields[googleconfig.CredentialsPath].(string)
	if !credentials.Kept(folder, kept) || filepath.Ext(kept) != ".json" || signed.Identity != "sa@project-a.iam.gserviceaccount.com" {
		t.Fatalf("a pasted key signed %+v, want the account to name a key file kept in %s", signed, filepath.Join(folder, credentials.Keys))
	}
	if got, err := os.ReadFile(kept); err != nil || strings.TrimSpace(string(got)) != string(raw) {
		t.Errorf("the kept key file holds %q (%v), want the pasted key", got, err)
	}
	if info, err := os.Stat(kept); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("the kept key file is %v (%v), want it readable by its user alone", info, err)
	}

	path := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	signed, _, err = sign(other, path)
	if err != nil {
		t.Fatalf("a key path gave %v", err)
	}
	if named, _ := signed.Fields[googleconfig.CredentialsPath].(string); named != path {
		t.Errorf("a key path signed the account with %q, want %q", named, path)
	}
	if _, err := os.Stat(filepath.Join(other, credentials.Keys)); !os.IsNotExist(err) {
		t.Errorf("a key path kept a file in the keys folder (%v)", err)
	}

	if _, _, err := sign(other, `{"type": "authorized_user"}`); err == nil || !strings.Contains(err.Error(), "not a valid Google service account key") {
		t.Errorf("pasted text that is no service account key gave %v, want it refused", err)
	}
	if _, err := os.Stat(filepath.Join(other, credentials.Keys)); !os.IsNotExist(err) {
		t.Errorf("refused pasted text kept a file in the keys folder (%v)", err)
	}
}
