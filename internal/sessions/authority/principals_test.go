package authority

import (
	"errors"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// TestPrincipalForms verifies Principal construction and Kind/Subject/Prefix accessors.
func TestPrincipalForms(t *testing.T) {
	cases := []struct {
		kind    PrincipalKind
		subject string
		want    Principal
	}{
		{PrincipalLocal, "4f2a-1700000000", "local:4f2a-1700000000"},
		{PrincipalMessaging, "telegram", "messaging:telegram"},
		{PrincipalAPI, "key-1", "api:key-1"},
		{PrincipalKanban, "board-a", "kanban:board-a"},
		{PrincipalWebhook, "deploys", "webhook:deploys"},
		{PrincipalSubagent, "20260101_120000_abcdef", "subagent:20260101_120000_abcdef"},
		{PrincipalInternal, "notice", "internal:notice"},
		{PrincipalCron, "", "cron-owner"},
		{PrincipalLocal, "host:with:colons", "local:host:with:colons"},
	}
	for _, c := range cases {
		got := c.kind.With(c.subject)
		if got != c.want {
			t.Errorf("%s.With(%q) = %q, want %q", c.kind, c.subject, got, c.want)
		}
		if got.Kind() != c.kind || got.Subject() != c.subject {
			t.Errorf("%q parsed as kind=%q subject=%q, want kind=%q subject=%q", got, got.Kind(), got.Subject(), c.kind, c.subject)
		}
		if c.subject != "" && !strings.HasPrefix(string(got), c.kind.Prefix()) {
			t.Errorf("%q missing prefix %q", got, c.kind.Prefix())
		}
	}
	if CronPrincipal != PrincipalCron.With("") || CronPrincipal.Kind() != PrincipalCron || CronPrincipal.Subject() != "" {
		t.Errorf("CronPrincipal = %q (kind %q), want singleton cron-owner", CronPrincipal, CronPrincipal.Kind())
	}
	if PrincipalMessaging.Prefix() != "messaging:" {
		t.Errorf("PrincipalMessaging.Prefix() = %q, want messaging:", PrincipalMessaging.Prefix())
	}
	if strings.HasPrefix(string(PrincipalMessaging.With("slack")), PrincipalLocal.Prefix()) {
		t.Error("messaging principal unexpectedly matched local prefix")
	}
}

// TestIdentity verifies UTF-8 and 1024-rune length limits for Identity and Principal.Check.
func TestIdentity(t *testing.T) {
	refused := []struct {
		name, value string
	}{
		{"empty", ""},
		{"1025 characters", strings.Repeat("p", 1025)},
		{"1025 non-ASCII characters", strings.Repeat("é", 1025)},
		{"invalid UTF-8", "p\xff"},
	}
	for _, c := range refused {
		err := Identity("principal_id", c.value)
		if !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "principal_id", "")) {
			t.Errorf("%s: Identity = %v, want invalid_params for principal_id", c.name, err)
		}
	}
	for _, value := range []string{"p", strings.Repeat("p", 1024), strings.Repeat("é", 1024), "local:host:1", " "} {
		if err := Identity("request_id", value); err != nil {
			t.Errorf("Identity(%q) = %v, want nil", value, err)
		}
	}
	if err := Principal("").Check(); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "principal_id", "")) {
		t.Errorf("Principal(\"\").Check() = %v, want invalid_params for principal_id", err)
	}
	if err := PrincipalAPI.With("key-1").Check(); err != nil {
		t.Errorf("API principal Check failed: %v", err)
	}
}

// TestRequestID verifies passthrough of non-empty IDs and 32-hex random ID generation when empty.
func TestRequestID(t *testing.T) {
	if got := RequestID("req-1"); got != "req-1" {
		t.Errorf("RequestID(req-1) = %q, want req-1", got)
	}
	first, second := RequestID(""), RequestID("")
	for _, id := range []string{first, second} {
		if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
			t.Errorf("RequestID(\"\") = %q, want 32 lowercase hex digits", id)
		}
	}
	if first == second {
		t.Errorf("generated duplicate request IDs %q", first)
	}
}
