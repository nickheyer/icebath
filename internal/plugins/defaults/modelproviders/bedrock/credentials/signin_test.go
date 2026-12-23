package credentials

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
)

func TestCredentialsFileSignInDoesNotHijackAPIKeyType(t *testing.T) {
	if CredentialsFile.Type == credentials.APIKey {
		t.Fatalf("CredentialsFile.Type = %q; must not equal credentials.APIKey or raw Bedrock API keys get treated as file paths", CredentialsFile.Type)
	}
	if CredentialsFile.Type == "" {
		t.Fatal("CredentialsFile.Type must be non-empty")
	}
}

func TestVerifyAndSignAllowsLeastPrivilegeListDeniedAndRejectsInvalidCreds(t *testing.T) {
	var code string
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "foundation-models") {
			w.Header().Set("x-amzn-ErrorType", code)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"denied"}`))
			return
		}
		// STS GetCallerIdentity response
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:role/least-priv</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>`))
	}))
	defer srv.Close()

	envMap := map[string]string{
		"AWS_ACCESS_KEY_ID":        "AKIAIOSFODNN7EXAMPLE",
		"AWS_SECRET_ACCESS_KEY":    "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"AWS_REGION":               "us-east-1",
		"AWS_ENDPOINT_URL_BEDROCK": srv.URL,
		"AWS_ENDPOINT_URL_STS":     srv.URL,
	}
	lookup := func(name string) (string, bool) {
		v, ok := envMap[name]
		return v, ok
	}

	t.Run("accepts least-privilege role when ListFoundationModels returns AccessDeniedException", func(t *testing.T) {
		code, status = "AccessDeniedException", http.StatusForbidden
		var out bytes.Buffer
		p := &credentials.Prompter{Ctx: t.Context(), Out: &out}
		chain := aws.NewChain(aws.Options{Lookup: lookup, MFA: aws.NoMFA})
		signed, err := verifyAndSign(p, chain, lookup, "", "")
		if err != nil {
			t.Fatalf("verifyAndSign() rejected least-privilege role: %v", err)
		}
		if signed.Identity != "arn:aws:iam::123456789012:role/least-priv" {
			t.Errorf("Identity = %q, want STS ARN", signed.Identity)
		}
		if !strings.Contains(out.String(), "ListFoundationModels") {
			t.Errorf("expected note explaining ListFoundationModels restriction, got: %s", out.String())
		}
	})

	t.Run("rejects genuinely invalid credentials", func(t *testing.T) {
		code, status = "UnrecognizedClientException", http.StatusForbidden
		var out bytes.Buffer
		p := &credentials.Prompter{Ctx: t.Context(), Out: &out}
		chain := aws.NewChain(aws.Options{Lookup: lookup, MFA: aws.NoMFA})
		if _, err := verifyAndSign(p, chain, lookup, "", ""); err == nil {
			t.Fatal("verifyAndSign() accepted invalid credentials (UnrecognizedClientException)")
		}
	})
}

// TestACredentialsFileIsTakenAsItsContentsOrItsPath verifies that the AWS credentials file sign-in asks for a file, keeps a file pasted
// as its contents in the profile's keys folder, readable by its user alone, for the account to name as it names a path, takes a path as
// it is, and leaves no kept file behind when the sign-in fails.
func TestACredentialsFileIsTakenAsItsContentsOrItsPath(t *testing.T) {
	code, status := "AccessDeniedException", http.StatusForbidden
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "foundation-models") {
			w.Header().Set("x-amzn-ErrorType", code)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"denied"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:user/file-user</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>`))
	}))
	defer srv.Close()
	values := map[string]string{"AWS_REGION": "us-east-1", "AWS_ENDPOINT_URL_BEDROCK": srv.URL, "AWS_ENDPOINT_URL_STS": srv.URL,
		"AWS_CONFIG_FILE": filepath.Join(t.TempDir(), "absent-config")}
	contents := "[default]\naws_access_key_id = AKIAIOSFODNN7EXAMPLE\naws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	// sign runs the sign-in with answer given to its file question, and returns what it signed and the question it asked.
	sign := func(folder, answer string) (credentials.Signed, string, error) {
		var asked string
		var out bytes.Buffer
		p := &credentials.Prompter{Ctx: context.Background(), Out: &out, Folder: folder,
			File: func(label string) (string, bool) {
				asked = label
				return answer, true
			},
			Ask: func(label string, _ bool) (string, bool) {
				t.Errorf("the sign-in asked %q apart from its file question", label)
				return "", false
			},
			Env: func(name string) string { return values[name] }}
		signed, err := CredentialsFile.Run(p)
		return signed, asked, err
	}

	folder := t.TempDir()
	signed, asked, err := sign(folder, contents+"\n")
	if err != nil {
		t.Fatalf("a pasted credentials file gave %v", err)
	}
	if !strings.Contains(asked, "contents") || !strings.Contains(asked, "path on the computer icebath runs on") {
		t.Errorf("the sign-in asked %q, want it to take the file's contents or a path", asked)
	}
	kept, _ := signed.Fields[bedrockconfig.CredentialsPath].(string)
	if !credentials.Kept(folder, kept) || filepath.Ext(kept) != ".ini" || signed.Fields[bedrockconfig.Profile] != "default" {
		t.Fatalf("a pasted credentials file signed %+v, want the account to name a file kept in %s", signed, filepath.Join(folder,
			credentials.Keys))
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != contents+"\n" {
		t.Errorf("the kept file holds %q (%v), want the pasted file", got, err)
	}
	if info, err := os.Stat(kept); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("the kept file is %v (%v), want it readable by its user alone", info, err)
	}

	path := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(path, []byte(contents+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if signed, _, err = sign(other, path); err != nil {
		t.Fatalf("a credentials file path gave %v", err)
	}
	if named, _ := signed.Fields[bedrockconfig.CredentialsPath].(string); named != path {
		t.Errorf("a credentials file path signed the account with %q, want %q", named, path)
	}
	if _, err := os.Stat(filepath.Join(other, credentials.Keys)); !os.IsNotExist(err) {
		t.Errorf("a credentials file path kept a file in the keys folder (%v)", err)
	}

	code = "UnrecognizedClientException"
	failing := t.TempDir()
	if _, _, err := sign(failing, contents); err == nil {
		t.Fatal("a pasted credentials file AWS refuses signed in")
	}
	if left, _ := os.ReadDir(filepath.Join(failing, credentials.Keys)); len(left) != 0 {
		t.Errorf("a failed sign-in left %d kept files behind", len(left))
	}
}

// TestAWSFileContentsAreToldFromAPath verifies that text whose first line apart from blank lines and comments is a [profile] header is
// taken as the contents of an AWS file, and anything else as a path.
func TestAWSFileContentsAreToldFromAPath(t *testing.T) {
	for text, want := range map[string]bool{
		"[default]\naws_access_key_id = A":             true,
		"\n# keys\n; more\n[profile work]\nregion = x": true,
		"~/.aws/credentials":                           false,
		"/home/user/[default]":                         false,
		"[]":                                           false,
		"# only a comment":                             false,
	} {
		if got := awsINI(text); got != want {
			t.Errorf("awsINI(%q) = %t, want %t", text, got, want)
		}
	}
}
