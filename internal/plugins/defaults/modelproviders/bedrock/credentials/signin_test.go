package credentials

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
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
