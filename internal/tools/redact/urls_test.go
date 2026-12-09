package redact

import (
	"strings"
	"testing"
)

// Incoming webhook addresses of the issue: Slack, Discord and a Teams connector
var (
	urlSlackHook   = "https://hooks.slack.com/services/T00000000/B00000000/" + strings.Repeat("X", 24)
	urlDiscordHook = "https://discord.com/api/webhooks/1234567890123456789/AbCdEf-GhIjKlMnOpQrStUvWxYz0123456789"
	urlTeamsHook   = "https://acme.webhook.office.com/webhookb2/abc-def@ghi/IncomingWebhook/0123456789abcdef/aaaa-bbbb"
)

// The secret of a Teams workflow and of a Slack trigger, and the addresses that carry them
const (
	urlWorkflowSig   = "Xq9vT2mK8pL4rN6sW0yZ3aB5cD7eF1gH9jJ2kL4mN6o"
	urlTriggerSecret = "a1b2c3d4e5f60718293a4b5c6d7e8f90"
	urlTeamsWorkflow = "https://prod-27.westus.logic.azure.com:443/workflows/0a1b2c3d4e5f67890a1b2c3d4e5f6789" +
		"/triggers/manual/paths/invoke?api-version=2016-06-01&sp=%2Ftriggers%2Fmanual%2Frun&sv=1.0&sig=" + urlWorkflowSig
	urlPowerPlatform = "https://default0a1b2c3d4e5f.67.environment.api.powerplatform.com:443/powerautomate" +
		"/automations/direct/workflows/0a1b2c3d4e5f67890a1b2c3d4e5f6789/triggers/manual/paths" +
		"/invoke?api-version=1&sp=%2Ftriggers%2Fmanual%2Frun&sv=1.0&sig=" + urlWorkflowSig
	urlSlackTrigger = "https://hooks.slack.com/triggers/T0123ABCD/7412589630125/" + urlTriggerSecret
)

// The address of an incoming webhook is itself the credential: its secret segment is masked in every shape a tool prints it in, with the
// mark that keeps nothing in a file read, while the host and ids stay readable and ordinary addresses pass
func TestURLsWebhookSecrets(t *testing.T) {
	was := learned.Load()
	t.Cleanup(func() { learned.Store(was) })
	learned.Store(nil)
	for _, c := range [][2]string{
		{urlSlackHook, "hooks.slack.com/services/T00000000/B00000000/"},
		{urlDiscordHook, "discord.com/api/webhooks/1234567890123456789/"},
		{urlTeamsHook, "acme.webhook.office.com/webhookb2/"},
	} {
		out := Shapes("posting to "+c[0], Mode{})
		shapeLeaks(t, out, c[0])
		shapeKeeps(t, out, c[1])
	}
	out := Shapes("webhook: "+urlSlackHook, Mode{Read: true})
	shapeLeaks(t, out, urlSlackHook, strings.Repeat("X", 4))
	shapeKeeps(t, out, "redacted-secret")
	for _, text := range []string{"see https://api.slack.com/messaging/webhooks for setup", "docs at https://example.com/api/webhooks/overview",
		"GET https://discord.com/api/v10/users/@me"} {
		if got := Shapes(text, Mode{}); got != text {
			t.Errorf("Shapes(%q) changed it to %q", text, got)
		}
	}
	for _, c := range [][2]string{{urlTeamsWorkflow, urlWorkflowSig}, {urlPowerPlatform, urlWorkflowSig}, {urlSlackTrigger, urlTriggerSecret}} {
		address, secret := c[0], c[1]
		dump := Command("", "TEAMS_WEBHOOK_URL="+address+"\n", "cat .env", Mode{}, nil)
		plain := Command("", `curl -X POST "`+address+`"`+"\n", "history", Mode{}, nil)
		read := Shapes("platforms:\n  teams:\n    incoming_webhook_url: \""+address+"\"\n", Mode{Read: true})
		logged := Logged("POST " + address + " -> 202")
		for _, out := range []string{dump, plain, read, logged} {
			shapeLeaks(t, out, secret, secret[6:len(secret)-4])
		}
		shapeKeeps(t, plain, `"`+address[:strings.Index(address, secret)])
		if !strings.HasSuffix(strings.TrimRight(plain, " \n"), `"`) {
			t.Errorf("the closing quote of %q went: %q", address, plain)
		}
		shapeKeeps(t, read, "redacted-secret")
	}
	if out := Shapes(`url: "`+urlTeamsHook+`"`, Mode{Read: true}); strings.Contains(out, urlTeamsHook) || !strings.HasSuffix(out, `"`) {
		t.Errorf("a Teams connector in quotes gave %q", out)
	}
	for _, text := range []string{
		"https://prod-27.westus.logic.azure.com:443/workflows/abc/runs?api-version=2016-06-01",
		"https://management.azure.com/subscriptions/x/workflows/y?api-version=2019-05-01",
		"https://app.slack.com/client/T0123ABCD/C0123ABCD", "https://slack.com/help/articles/360041352714",
		"https://api.slack.com/automation/triggers/webhook",
	} {
		if got := Command("", text, "echo", Mode{}, nil); got != text {
			t.Errorf("Command changed %q to %q", text, got)
		}
		if got := Shapes(text, Mode{Read: true}); got != text {
			t.Errorf("a file read changed %q to %q", text, got)
		}
	}
	leaks := map[string]string{urlSlackHook: strings.Repeat("X", 12), urlDiscordHook: "GhIjKlMnOp", urlTeamsHook: "0123456789abcdef"}
	for _, template := range []string{"TEAMS_INCOMING_WEBHOOK_URL=%s", `{"incoming_webhook_url": "%s"}`, "incoming_webhook_url: %s", "curl -X POST %s"} {
		for hook, leak := range leaks {
			for _, scheme := range []string{"https://", "http://"} {
				address := scheme + strings.TrimPrefix(hook, "https://")
				text := strings.Replace(template, "%s", address, 1)
				for _, m := range []Mode{{}, {Read: true}} {
					out := Shapes(text, m)
					shapeLeaks(t, out, address, leak)
				}
			}
		}
	}
}

// Slack's Workflow Builder address masks its last segment and keeps its public numeric id, equivalent spellings of a webhook host mask
// the same, a Teams connector mask stops where the address does, and a second pass leaves every mask alone
func TestURLsWebhookShapes(t *testing.T) {
	const secret = "AbCdEfGhIjKlMnOpQrStUvWx"
	builder := "https://hooks.slack.com/workflows/T01ABCDEF/A02BCDEFG/412345678901234567/" + secret
	for _, m := range []Mode{{}, {Read: true}} {
		out := Shapes(builder, m)
		shapeLeaks(t, out, secret[6:len(secret)-4])
		shapeKeeps(t, out, "/A02BCDEFG/412345678901234567/")
		if again := Shapes(out, Mode{}); again != out {
			t.Errorf("a second pass changed %q to %q", out, again)
		}
	}
	shapeLeaks(t, Shapes("https://hooks.slack.com/services/T0123ABCD/B0123ABCD/"+secret+"/", Mode{}), secret[6:len(secret)-4])
	for _, prefix := range []string{"https://hooks.slack.com.:443/services/T0123ABCD/B0123ABCD/", "https://hooks.slack-gov.com/services/T0123ABCD/B0123ABCD/",
		"https://www.discord.com/api/webhooks/1234567890123456789/"} {
		out := Shapes(prefix+secret, Mode{})
		shapeLeaks(t, out, secret[6:len(secret)-4])
		if !strings.HasPrefix(out, prefix) {
			t.Errorf("the host of %q changed: %q", prefix, out)
		}
	}
	connector := "https://acme.webhook.office.com/webhookb2/a1b2c3d4-e5f6@a7b8c9d0-e1f2/IncomingWebhook/" +
		strings.Repeat("0123456789abcdef", 2) + "/V2" + secret
	for _, template := range []string{"[hook](%s) next", "use `%s` here", "url=%s,status=200", "Posted to %s."} {
		text := strings.Replace(template, "%s", connector, 1)
		suffix := text[strings.Index(text, connector)+len(connector):]
		for _, m := range []Mode{{}, {Read: true}} {
			out := Shapes(text, m)
			shapeLeaks(t, out, secret[6:len(secret)-4])
			if !strings.HasSuffix(out, suffix) {
				t.Errorf("the text after a Teams connector in %q went: %q", text, out)
			}
			if again := Shapes(out, Mode{}); again != out {
				t.Errorf("a second pass changed %q to %q", out, again)
			}
		}
	}
	// Repeated workflow addresses and paths stay linear: every repeat of that rule is capped
	for _, text := range []string{
		strings.Repeat("https://a.logic.azure.com/workflows/", 1400),
		"https://a.logic.azure.com/" + strings.Repeat("workflows/", 8000),
		strings.Repeat("https://a.logic.azure.com/"+strings.Repeat("b/", 8)+"workflows/"+strings.Repeat("c", 500)+"?"+strings.Repeat("a&", 300), 60),
	} {
		Shapes(text, Mode{})
	}
}

// The password of user:pass user info and of NAME=user:pass under a name that says it holds one is masked at a forcing boundary, the
// user and host kept, while references, tags, digests, drives, ports, templates and samples stay as written in every mode
func TestURLsUserinfoAndBasicPairs(t *testing.T) {
	for _, c := range [][2]string{
		{"https://user:s3cretpw@host/path", "https://user:***@host/path"},
		{"git remote set-url origin https://me:hunter2pass@github.com/o/r.git", "git remote set-url origin https://me:***@github.com/o/r.git"},
		{"MY_PROXY_BASIC=user:s3cretpw", "MY_PROXY_BASIC=user:***"},
		{`env = ["MY_PROXY_BASIC=user:s3cretpw", "X=1"]`, `env = ["MY_PROXY_BASIC=user:***", "X=1"]`},
	} {
		if got := Shapes(c[0], Mode{Force: true}); got != c[1] {
			t.Errorf("Shapes(%q) gave %q, not %q", c[0], got, c[1])
		}
		shapeLeaks(t, Shapes(c[0], Mode{Force: true, Read: true, Secret: true}), "s3cretpw", "hunter2pass")
	}
	for _, text := range []string{
		"https://example.com/path", "git@github.com:org/repo.git", "ssh user@host", "user@example.com", "postgres://user@host/db",
		"https://user:${TOKEN}@host/x", "https://api.x.com/cb?code=abc123&s=1", "IMAGE=ubuntu:24.04-noble", "TAG=myrepo:latest-release",
		`SRC=C:\Users\me`, "CHECKSUM=sha256:" + strings.Repeat("ab12", 16), "TS=2026-01-01T10:00:00", "HOST=localhost:5432",
		"IMAGE=redis:7-alpine", "BRANCH=origin:feature-login2", "Server=tcp:db,1433;Initial Catalog=x", `url = f"https://{user}:{pw}@host"`,
		"The format is https://user:password@host", "PROXY_DEST=buildhost:Release2026/artifact.tar",
	} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}} {
			if got := Shapes(text, m); got != text {
				t.Errorf("Shapes(%q, %+v) changed it to %q", text, m, got)
			}
		}
	}
}

// A double quote ends a JSON string, so two strings side by side hold no user info, in the strict mode too, while a user info password
// is still masked
func TestURLsUserinfoStopsAtQuote(t *testing.T) {
	for _, text := range []string{`["https://a.com","u:longpassword1@y"]`, `"https://example.com","x@y.com"`} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}, {URLs: true}} {
			if got := Shapes(text, m); got != text {
				t.Errorf("Shapes(%q, %+v) changed it to %q", text, m, got)
			}
		}
	}
	if text := `{"@context":"https://schema.org","@type":"Thing"}`; Shapes(text, Mode{URLs: true}) != text {
		t.Errorf("the strict mode changed a JSON-LD context")
	}
	for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}} {
		shapeLeaks(t, Shapes("https://user:FakeSecret9876@host/path", m), "FakeSecret9876")
	}
}

// A network path with no scheme, //user:pass@host/share as mount takes it, has its password masked at a forcing boundary when the //
// starts a token, while comments, relative addresses, short notes and variable samples stay
func TestURLsNetworkPaths(t *testing.T) {
	for _, text := range []string{"//user:FakeSecret9876@host/share", "mount -t cifs //user:FakeSecret9876@host/share /mnt",
		`src="//user:FakeSecret9876@host/share"`, "`//user:FakeSecret9876@host`", "[//user:FakeSecret9876@host/a, //user:FakeSecret9876@host/b]"} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}} {
			shapeLeaks(t, Shapes(text, m), "FakeSecret9876")
		}
		shapeKeeps(t, Shapes(text, Mode{Force: true}), "//user:***@host")
	}
	for _, text := range []string{"// TO" + "DO: user:note@x", "//user:note@x", "//cdn.example.com/lib.js", `<a href="//example.com">`,
		"a//user:FakeSecret9876@h", "//user:${SMB_PASSWORD}@host/share", "//user:%SMB_PASSWORD%@host/share"} {
		for _, m := range []Mode{{Force: true}, {Force: true, Read: true, Secret: true}} {
			if got := Shapes(text, m); got != text {
				t.Errorf("Shapes(%q, %+v) changed it to %q", text, m, got)
			}
		}
	}
}

// A parameter name is read as Python folds its case, so a long s or a sharp s that folds into a name of the parameter list makes it one
func TestURLsParamNamesFoldAsPython(t *testing.T) {
	for _, c := range [][2]string{
		{"https://x.test/cb?%C5%BFession=Zq8vT3kP9wLm2x&view=public", "https://x.test/cb?%C5%BFession=***&view=public"},
		{"https://x.test/cb?%C5%BFig=Zq8vT3kP9wLm2x&view=public", "https://x.test/cb?%C5%BFig=***&view=public"},
		{"https://x.test/cb?pa%C3%9Fword=Zq8vT3kP9wLm2x&view=public", "https://x.test/cb?pa%C3%9Fword=***&view=public"},
	} {
		if got := Shapes(c[0], Mode{URLs: true}); got != c[1] {
			t.Errorf("Shapes(%q) gave %q, not %q", c[0], got, c[1])
		}
	}
}
