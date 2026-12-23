package server

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
)

// TestValidateAnswersWhatSetWouldDoAndWritesNothing verifies Validate: a value, typed text or an entry name is checked as Set, Put or
// Rename would take it, what they would refuse is answered with their sentence and error detail type, what they would store comes back
// with each secret masked, and nothing is written.
func TestValidateAnswersWhatSetWouldDoAndWritesNothing(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	validate := func(request *configv1.ValidateRequest) *configv1.ValidateResponse {
		t.Helper()
		answer, err := s.Validate(ctx, request)
		if err != nil {
			t.Fatalf("Validate(%s) = %v", request.GetKey(), err)
		}
		return answer
	}
	value := func(key, value string) *configv1.ValidateRequest {
		return &configv1.ValidateRequest{Key: key, Input: &configv1.ValidateRequest_Value{Value: value}}
	}
	text := func(key, text string) *configv1.ValidateRequest {
		return &configv1.ValidateRequest{Key: key, Input: &configv1.ValidateRequest_Text{Text: text}}
	}
	name := func(key, name, from string) *configv1.ValidateRequest {
		return &configv1.ValidateRequest{Key: key, Input: &configv1.ValidateRequest_Name{Name: name}, From: from}
	}
	for _, each := range []struct {
		request          *configv1.ValidateRequest
		problem, refusal string
	}{
		{value("net.home", "'http://example.com'"), "Home must start with https://.", ""},
		{text("net.home", "http://example.com"), "Home must start with https://.", ""},
		{value("net.tries", "0"), "Tries takes at least 1.", ""},
		{text("net.tries", "0"), "Tries takes at least 1.", ""},
		{value("net.public", "true"), publicConsent + " Confirm to enable it.", ConsentRefusal},
		{value("net.managed", "x"), "Managed is managed by Network servers. Change it with icebath.net.v1.NetService.", CustomRefusal},
		{value("net.servers", "{one: {port: 8080}}"), "Servers one: Command is required.", ""},
		{name("net.headers", "X-Custom", ""), "Headers takes no header named X-Custom. Nothing was changed. Valid headers: Authorization and " +
			"Accept.", ""},
		{name("net.headers", "Bad.Name", ""), "", ""},
	} {
		answer := validate(each.request)
		if each.problem == "" {
			if answer.GetProblem() == "" {
				t.Errorf("Validate(%s) found no problem, want one", each.request.GetKey())
			}
			continue
		}
		if answer.GetProblem() != each.problem || answer.GetRefusal() != each.refusal {
			t.Errorf("Validate(%s) = %q %q, want %q %q", each.request.GetKey(), answer.GetProblem(), answer.GetRefusal(), each.problem,
				each.refusal)
		}
	}
	// What a valid value stores, said as a settings list says it.
	if answer := validate(text("net.size", "2 GiB")); answer.GetProblem() != "" || answer.GetValue() != "2147483648" ||
		answer.GetShown() != "2 GB" {
		t.Errorf("Validate(net.size, 2 GiB) = %+v, want 2147483648 shown as 2 GB", answer)
	}
	if answer := validate(&configv1.ValidateRequest{Key: "net.size", Input: &configv1.ValidateRequest_Value{Value: "3"}, Tag: "GiB"}); answer.GetValue() != "3221225472" {
		t.Errorf("Validate(net.size, 3 GiB) value = %q, want 3221225472", answer.GetValue())
	}
	if answer := validate(&configv1.ValidateRequest{Key: "net.public", Input: &configv1.ValidateRequest_Value{Value: "true"}, Consented: true}); answer.GetProblem() != "" || answer.GetValue() != "true" {
		t.Errorf("Validate(net.public, true) with consent = %+v, want it valid", answer)
	}
	if err := cfg.Set("net.servers", map[string]any{"one": map[string]any{"command": "run"}}); err != nil {
		t.Fatal(err)
	}
	if answer := validate(value("net.servers.one.oauth.client_secret", "'a-new-secret-value'")); answer.GetProblem() != "" ||
		answer.GetValue() != config.Hidden || strings.Contains(answer.GetShown(), "a-new-secret-value") {
		t.Errorf("Validate of a secret = %+v, want it masked", answer)
	}
	if got := config.Dig(cfg.Stored("net.servers"), "one.oauth"); got != nil {
		t.Errorf("Validate wrote the secret's group: %v", got)
	}
	// A name another entry holds is taken unless it is the entry being renamed.
	if err := cfg.Set("net.headers", map[string]any{"Accept": "text/plain"}); err != nil {
		t.Fatal(err)
	}
	if answer := validate(name("net.headers", "accept", "")); answer.GetProblem() != "Headers already holds a header named Accept. Choose another name." {
		t.Errorf("Validate of a taken name = %q", answer.GetProblem())
	}
	if answer := validate(name("net.headers", "accept", "Accept")); answer.GetProblem() != "" {
		t.Errorf("Validate of the same entry in another case = %q, want it valid", answer.GetProblem())
	}
	if _, err := s.Validate(ctx, &configv1.ValidateRequest{Key: "net.tries"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Validate with nothing to check = %v, want CodeInvalidArgument", err)
	}
	for _, key := range []string{"net.home", "net.tries", "net.public", "net.managed", "net.size"} {
		if cfg.Stored(key) != nil {
			t.Errorf("Validate wrote %s = %v", key, cfg.Stored(key))
		}
	}
	if _, held := cfg.Dotenv()[credential.Variable("net.servers.one.oauth.client_secret")]; held {
		t.Error("Validate saved a secret to the keys file")
	}
}

// TestRenameMovesAnEntryWithItsSecrets verifies Rename: a name another entry holds is refused, a new letter case of the same entry is
// taken where the table ignores case, a name the table does not take is refused, an entry of a table a feature manages is refused, and
// a renamed entry keeps every field, its secrets included.
func TestRenameMovesAnEntryWithItsSecrets(t *testing.T) {
	s, cfg := rulesFixture(t)
	ctx := context.Background()
	if _, err := s.Set(ctx, &configv1.SetRequest{Key: "net.servers",
		Value: "{one: {command: run, oauth: {client_secret: a-secret-of-some-length}}, two: {command: go}}"}); err != nil {
		t.Fatal(err)
	}
	rename := func(key, to string) (*configv1.RenameResponse, error) {
		return s.Rename(ctx, &configv1.RenameRequest{Key: key, To: to})
	}
	_, err := rename("net.servers.one", "two")
	refusedWith(t, err, connect.CodeAlreadyExists, "", "Servers already holds a server named two. Choose another name.")
	_, err = rename("net.servers.three", "four")
	refusedWith(t, err, connect.CodeNotFound, "", "Servers holds no server named three. Nothing was changed.")
	_, err = rename("net.pool.a", "b")
	refusedWith(t, err, connect.CodeFailedPrecondition, CustomRefusal, "Pool is managed by the feature that owns it, so settings cannot change it.")
	secret := config.Dig(cfg.Stored("net.servers"), "one.oauth.client_secret")
	if secret == nil || secret == "a-secret-of-some-length" {
		t.Fatalf("stored secret = %v, want a reference to the keys file", secret)
	}
	answer, err := rename("net.servers.one", "three")
	if err != nil {
		t.Fatal(err)
	}
	if got := config.Dig(cfg.Stored("net.servers"), "three.oauth.client_secret"); got != secret ||
		config.Dig(cfg.Stored("net.servers"), "three.command") != "run" || config.Dig(cfg.Stored("net.servers"), "one") != nil {
		t.Errorf("after rename, servers = %v, want entry three holding the secret of one", cfg.Stored("net.servers"))
	}
	if answer.GetNote() != "Renamed one to three." || answer.GetSetting().GetKey() != "net.servers" {
		t.Errorf("Rename answered %q with %q, want the note and the table", answer.GetNote(), answer.GetSetting().GetKey())
	}
	if err := cfg.Set("net.headers", map[string]any{"Accept": "text/plain"}); err != nil {
		t.Fatal(err)
	}
	_, err = rename("net.headers.Accept", "X-Other")
	refusedWith(t, err, connect.CodeInvalidArgument, "",
		"Headers takes no header named X-Other. Nothing was changed. Valid headers: Authorization and Accept.")
	if _, err := rename("net.headers.Accept", "accept"); err != nil {
		t.Fatalf("new letter case refused: %v", err)
	}
	headers, _ := cfg.Stored("net.headers").(map[string]any)
	if _, held := headers["accept"]; !held {
		t.Errorf("headers = %v, want the entry spelled accept", cfg.Stored("net.headers"))
	}
}
