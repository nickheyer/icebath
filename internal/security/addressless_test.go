package security

import (
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// TestAddresslessKeepsPatternsAndHidesPasswords verifies that Addressless says an address without its credentials, query or fragment
// however it is spelled, a reference as its scheme, host, port or password and an address too malformed to parse included, while a
// text that is no address keeps every character but a password redact recognizes in it. A pattern is never an address: its
// quantifiers, groups, anchors and any userinfo it matches stay as written, also when it names its scheme as written or parses as an
// address with a host, where they were cut away as a query, a fragment or credentials.
func TestAddresslessKeepsPatternsAndHidesPasswords(t *testing.T) {
	for text, want := range map[string]string{
		`^https?://(www\.)?example\.com/.*$`:                  `^https?://(www\.)?example\.com/.*$`,
		`(http|https)://example\.com/(docs|api)?#top`:         `(http|https)://example\.com/(docs|api)?#top`,
		`https?://user@example\.com/a?`:                       `https?://user@example\.com/a?`,
		`*://*.example.com/*`:                                 `*://*.example.com/*`,
		`^https://(www\.)?example\.com/.*$`:                   `^https://(www\.)?example\.com/.*$`,
		`^https://example\.com/(a|b)?$`:                       `^https://example\.com/(a|b)?$`,
		`https://example\.com/(a|b)?`:                         `https://example\.com/(a|b)?`,
		`https://(www.)?example.com`:                          `https://(www.)?example.com`,
		`https://example.com/(docs|api)?`:                     `https://example.com/(docs|api)?`,
		`https://[a-z]+.example.com/`:                         `https://[a-z]+.example.com/`,
		`(?i)https://example.com/x?`:                          `(?i)https://example.com/x?`,
		`https://example.com/.*?x`:                            `https://example.com/.*?x`,
		`https://example.com/docs$`:                           `https://example.com/docs$`,
		`https://example.com/a?$`:                             `https://example.com/a?$`,
		`https://example.com/.+?x`:                            `https://example.com/.+?x`,
		`https://(www|api).example.com/v1/x?`:                 `https://(www|api).example.com/v1/x?`,
		`/usr/local/bin/tool`:                                 `/usr/local/bin/tool`,
		`C:\Users\person\file.txt`:                            `C:\Users\person\file.txt`,
		`vendor/model-a`:                                      `vendor/model-a`,
		`${HOME}/.config/app`:                                 `${HOME}/.config/app`,
		`${HOME}/.npm/@scope/pkg`:                             `${HOME}/.npm/@scope/pkg`,
		`${VAR}`:                                              `${VAR}`,
		`${bitwarden:item}`:                                   `${bitwarden:item}`,
		`echo http://example.com/?q=1`:                        `echo http://example.com/?q=1`,
		`git@github.com:owner/repo.git`:                       `git@github.com:owner/repo.git`,
		`+15551234567`:                                        `+15551234567`,
		"https://person:p-secret@example.com/path?k=q#f":      "https://example.com/path",
		"http://person:p-secret@[::1]:8080/x?token=q":         "http://[::1]:8080/x",
		"http://person:p-secret@::1:8080":                     "http://::1:8080",
		"http://person:pa%ZZsecret@example.com/x":             "http://example.com/x",
		"https://person:pa/ss-secret@example.com/x":           "https://example.com/x",
		"PROXY=http://person:p-secret@proxy.example:3128":     "PROXY=http://proxy.example:3128",
		"${SCHEME}://person:p-secret@example.com/x":           "${SCHEME}://example.com/x",
		"${SCHEME}://${HOST}":                                 "${SCHEME}://${HOST}",
		"postgres://${DB_USER}:${DB_PASS}@db:5432/x?ssl=1":    "postgres://db:5432/x",
		"http://person:p-secret@localhost:${PORT}/x":          "http://localhost:${PORT}/x",
		"redis://:p-secret@localhost:6379/0":                  "redis://localhost:6379/0",
		"https://user:p-secret@en.example.org/wiki/Go_(lang)": "https://en.example.org/wiki/Go_(lang)",
		"https://fonts.example/css?family=A|B&key=k-secret":   "https://fonts.example/css",
		"${BASE}/v1?token=t-secret":                           "${BASE}/v1",
		"${BASE}?token=t-secret#f-secret":                     "${BASE}",
		"${HOST}:8443/v1?token=t-secret":                      "${HOST}:8443/v1",
		"${HOST}:${PORT}/v1#f-secret":                         "${HOST}:${PORT}/v1",
		"curl http://person:p-secret@example.com/x":           "curl http://***:***@example.com/x",
		"curl https://example.com/x?token=t-secret":           "curl https://example.com/x?token=***",
		// The host and the path are said as written, not as net/url escapes them again; the scheme in lower case, as net/url says it.
		"https://person:p-secret@tg.example/bot{token}/":    "https://tg.example/bot{token}/",
		"https://person:p-secret@bücher.example/straße?k=q": "https://bücher.example/straße",
		"HTTPS://person:p-secret@Example.COM/A b":           "https://Example.COM/A b",
		"https://example.com/a%2Fb?q=1":                     "https://example.com/a%2Fb",
	} {
		got := Addressless(config.Setting{}, text)
		if got != want {
			t.Errorf("Addressless(%q) = %q, want %q", text, got, want)
		}
		if strings.Contains(got, "secret") {
			t.Errorf("Addressless(%q) = %q still holds the password", text, got)
		}
	}
	// A setting that holds paths holds no address that begins with a reference, so a "?" or "#" in its path is no query or fragment.
	paths := config.Setting{Key: "logs.files", Default: []string{}, Path: &config.Path{Kind: config.PathFile}}
	for _, text := range []string{"${HOME}/logs/app-?.log", "${ICEBATH_HOME}/notes/#inbox.md"} {
		if got := Addressless(paths, text); got != text {
			t.Errorf("Addressless(path setting, %q) = %q, want it whole", text, got)
		}
		if got := Keyless(paths, text); got != text {
			t.Errorf("Keyless(path setting, %q) = %q, want it whole", text, got)
		}
	}
}

// TestAnAddressThatLooksLikeAPatternIsStillAnAddress verifies that an address holding what a pattern holds too (a "$" at its end, a
// ")?" or "]?" right before its query, a "^" in its password) is said as an address when it holds a user before its host or a parameter
// in its query or fragment, which a pattern never needs and an address may keep a key in: the settings status cuts its credentials,
// query and fragment, as the owner's status did for every text that parses as an address with a host, and Keyless masks the value of a
// parameter that names a credential. A pattern, a caret beginning it, a group, an alternative or a class included, stays whole.
func TestAnAddressThatLooksLikeAPatternIsStillAnAddress(t *testing.T) {
	for text, want := range map[string][2]string{
		"http://[::1]?token=t-secret":                              {"http://[::1]", "http://[::1]?token=***"},
		"http://[::1]?api-version=1&key=k-secret":                  {"http://[::1]", "http://[::1]?api-version=1&key=***"},
		"https://en.example.org/wiki/Go_(lang)?token=t-secret":     {"https://en.example.org/wiki/Go_(lang)", "https://en.example.org/wiki/Go_(lang)?token=***"},
		"https://example.com/x?password=p-secret$":                 {"https://example.com/x", "https://example.com/x?password=***"},
		"https://example.com/x?sig=s-secret$":                      {"https://example.com/x", "https://example.com/x?sig=***"},
		"https://example.com/(a)?b=1#access_token=t-secret":        {"https://example.com/(a)", "https://example.com/(a)?b=1"},
		"https://person:p-secret$@example.com/docs$":               {"https://example.com/docs$", "https://example.com/docs$"},
		"https://person:pa^ss-secret@example.com/x?token=t-secret": {"https://example.com/x", "https://example.com/x?token=***"},
		"${BASE}?token=t-secret$":                                  {"${BASE}", "${BASE}?token=***"},
		`^https://(www\.)?example\.com/.*$`:                        {`^https://(www\.)?example\.com/.*$`, `^https://(www\.)?example\.com/.*$`},
		`(^|[^\w@])@?icebath\b[,:\-]?`:                             {`(^|[^\w@])@?icebath\b[,:\-]?`, `(^|[^\w@])@?icebath\b[,:\-]?`},
		"https?://[^/]+.example.com/*":                             {"https?://[^/]+.example.com/*", "https?://[^/]+.example.com/*"},
		"https://example.com/(docs|api)?":                          {"https://example.com/(docs|api)?", "https://example.com/(docs|api)?"},
		"https://example.com/docs$":                                {"https://example.com/docs$", "https://example.com/docs$"},
		"http://[::1]?":                                            {"http://[::1]?", "http://[::1]?"},
		"^https://example.com/a?":                                  {"^https://example.com/a?", "^https://example.com/a?"},
		"https://x[^/]y.example.com/a?":                            {"https://x[^/]y.example.com/a?", "https://x[^/]y.example.com/a?"},
		"https://example.com/(^a)b?":                               {"https://example.com/(^a)b?", "https://example.com/(^a)b?"},
		"x|^https://example.com/a?":                                {"x|^https://example.com/a?", "x|^https://example.com/a?"},
		// Text that is no address but holds a pattern and a parameter loses the value of a parameter that names a credential.
		"curl https://example.com/x?token=t-secret$": {"curl https://example.com/x?token=***", "curl https://example.com/x?token=***"},
		`^https://example\.com/search\?q=.*$`:        {`^https://example\.com/search\?q=.*$`, `^https://example\.com/search\?q=.*$`},
		"${BASE}/x.* ?token=t-secret":                {"${BASE}/x.* ?token=***", "${BASE}/x.* ?token=***"},
		"x.* ;token=t-secret":                        {"x.* ;token=***", "x.* ;token=***"},
		"x.* a=1&token=t-secret":                     {"x.* a=1&token=***", "x.* a=1&token=***"},
		"/webapp/x.*#access_token=t-secret":          {"/webapp/x.*#access_token=***", "/webapp/x.*#access_token=***"},
		"/webapp/x.*#sig=s-secret":                   {"/webapp/x.*#sig=***", "/webapp/x.*#sig=***"},
		// A parameter in a path is no query, so a pattern-like address with one is a pattern, which loses its value as other text does.
		"https://example.com/a;token=t-secret/.*": {"https://example.com/a;token=***", "https://example.com/a;token=***"},
		// A pattern's "?" with no parameter after it is a quantifier, also after a reference for a scheme and host.
		"${BASE}/x.*?y": {"${BASE}/x.*?y", "${BASE}/x.*?y"},
	} {
		if got := Addressless(config.Setting{}, text); got != want[0] {
			t.Errorf("Addressless(%q) = %q, want %q", text, got, want[0])
		}
		if got := Keyless(config.Setting{}, text); got != want[1] {
			t.Errorf("Keyless(%q) = %q, want %q", text, got, want[1])
		}
	}
	// A setting that holds paths holds no address that begins with a reference, also when a parameter follows a pattern's "$".
	paths := config.Setting{Key: "logs.files", Default: []string{}, Path: &config.Path{Kind: config.PathFile}}
	if text := "${HOME}/logs/app-?.log?x=1$"; Keyless(paths, text) != text {
		t.Errorf("Keyless(path setting, %q) = %q, want it whole", text, Keyless(paths, text))
	}
	// A setting that allows only addresses holds no pattern, so an address too malformed to parse that looks like one (a "^" in its
	// password, a "%" in its host, a "$" at its end) loses its credentials, query and fragment at the status, and its credentials but
	// for the query Keyless keeps; a setting that allows other text too may hold a pattern, which stays whole.
	addresses := config.Setting{Key: "net.hook", Default: "", Starts: []string{"https://", "http://"}}
	for text, want := range map[string][2]string{
		"https://person:pa^ss-secret@exa%mple.com/x?token=t-secret$": {"https://exa%mple.com/x", "https://exa%mple.com/x?token=***"},
		"https://exa%mple.com/x.*?sig=s-secret#f-secret":             {"https://exa%mple.com/x.*", "https://exa%mple.com/x.*?sig=***"},
		"https://example.com/docs/.*?x":                              {"https://example.com/docs/.*", "https://example.com/docs/.*?x"},
		"https://person:p@ss-secret@exa%mple.com/a b?k=1#f-secret":   {"https://exa%mple.com/a b", "https://exa%mple.com/a b?k=1"},
	} {
		if got := Addressless(addresses, text); got != want[0] {
			t.Errorf("Addressless(address setting, %q) = %q, want %q", text, got, want[0])
		}
		if got := Keyless(addresses, text); got != want[1] {
			t.Errorf("Keyless(address setting, %q) = %q, want %q", text, got, want[1])
		}
	}
	// A list of addresses written as one text holds several addresses, each kept where the text is said whole, and said item by item.
	mirrors := config.Setting{Key: "net.mirrors", Default: []string{}, Starts: []string{"https://"}}
	const two = "https://person:p-secret@a.example https://person:q-secret@b.example"
	if got := Keyless(mirrors, two); !strings.Contains(got, "a.example") || !strings.Contains(got, "b.example") || strings.Contains(got, "secret") {
		t.Errorf("Keyless(list of addresses, %q) = %q, want both hosts without their passwords", two, got)
	}
	if got := Said(mirrors, two); got != "https://a.example, https://b.example" {
		t.Errorf("Said(list of addresses, %q) = %q", two, got)
	}
	if item, want := "https://person:pa^ss-secret@exa%mple.com/x?token=t-secret$", "https://exa%mple.com/x?token=***"; Keyless(mirrors, item) != want {
		t.Errorf("Keyless(list of addresses, %q) = %q, want %q", item, Keyless(mirrors, item), want)
	}
	mixed := config.Setting{Key: "net.route", Default: "", Starts: []string{"https://", "/"}}
	for _, text := range []string{"https://example.com/docs/.*?x", "/docs/(a|b)?"} {
		if got := Addressless(mixed, text); got != text {
			t.Errorf("Addressless(setting that allows a path, %q) = %q, want it whole", text, got)
		}
	}
	// A fragment, also a bare one, is where a shared link keeps its key, so a pattern-like address with one is an address.
	for text, want := range map[string]string{
		"https://example.com/x.*#k-secret": "https://example.com/x.*",
		"${BASE}/x.*#k-secret":             "${BASE}/x.*",
		"https://[::1]?#k-secret":          "https://[::1]",
	} {
		if got := Addressless(config.Setting{}, text); got != want {
			t.Errorf("Addressless(%q) = %q, want %q", text, got, want)
		}
		if got := Keyless(config.Setting{}, text); strings.Contains(got, "secret") {
			t.Errorf("Keyless(%q) = %q still holds the key", text, got)
		}
	}
}

// TestKeylessMasksTheWholeValueRedactReads verifies that Keyless masks the whole value of a parameter that names a credential, as
// redact reads one: an apostrophe that a letter, a digit or one of "_~+%-" follows stays inside it, also as its first character, and
// the value ends at a space, a double quote, an angle bracket or an apostrophe nothing of a value follows.
func TestKeylessMasksTheWholeValueRedactReads(t *testing.T) {
	for text, want := range map[string]string{
		"https://hooks.example/x?token=it's-secret&format=json":  "https://hooks.example/x?token=***&format=json",
		"https://hooks.example/x?token='t-secret&format=json":    "https://hooks.example/x?token=***&format=json",
		"https://hooks.example/x?password=p'-secret%27s":         "https://hooks.example/x?password=***",
		"https://hooks.example/x?token=t-secret' and more":       "https://hooks.example/x?token=***' and more",
		"https://hooks.example/x?token=t-secret\"&format=json":   "https://hooks.example/x?token=***\"&format=json",
		"https://hooks.example/x?token=t-secret (the main hook)": "https://hooks.example/x?token=*** (the main hook)",
		"https://hooks.example/x?token=t-secret>more":            "https://hooks.example/x?token=***>more",
		"https://hooks.example/x?token=t-secret<b":               "https://hooks.example/x?token=***<b",
		"https://hooks.example/x?token=t-secret'":                "https://hooks.example/x?token=***'",
		"https://hooks.example/x?token=it'%27s-secret":           "https://hooks.example/x?token=***",
		"https://hooks.example/x?token=it'5-secret&format=json":  "https://hooks.example/x?token=***&format=json",
		// A "?" stays inside a credential's value, as redact reads it, and after a value that ends, the query is read on.
		"https://hooks.example/x?password=pa?ss-secret":              "https://hooks.example/x?password=***",
		"https://hooks.example/x?token=ab?cd-secret&format=json":     "https://hooks.example/x?token=***&format=json",
		"https://hooks.example/x?a=1&token=ab?cd-secret;b=2":         "https://hooks.example/x?a=1&token=***;b=2",
		"https://hooks.example/x?token=t-secret (main)?key=k-secret": "https://hooks.example/x?token=*** (main)?key=***",
		"https://hooks.example/x?q=a?token=t-secret":                 "https://hooks.example/x?q=a?token=***",
		"${BASE}/v1?token=ab?cd-secret":                              "${BASE}/v1?token=***",
		// Only the value up to where it ends is a reference that names a secret, so it is kept.
		"https://hooks.example/x?token=${HOOK_TOKEN} (main hook)": "https://hooks.example/x?token=${HOOK_TOKEN} (main hook)",
	} {
		got := Keyless(config.Setting{}, text)
		if got != want {
			t.Errorf("Keyless(%q) = %q, want %q", text, got, want)
		}
	}
}

// TestKeylessKeepsTheQueryAPersonNeeds verifies that Keyless, which says a value where the owner's code showed it whole (the settings
// screen, /settings, the doctor), says an address without its credentials or fragment but with its query, masking only the value of a
// parameter whose name names a credential, and keeping a reference as that value, which names a secret without holding it. Anything
// that is no address is said as Addressless says it.
func TestKeylessKeepsTheQueryAPersonNeeds(t *testing.T) {
	for text, want := range map[string]string{
		"https://x.example/openai/deployments/d?api-version=2024-10-21":           "https://x.example/openai/deployments/d?api-version=2024-10-21",
		"https://person:p-secret@hooks.example/x?channel=alerts&token=t-secret":   "https://hooks.example/x?channel=alerts&token=***",
		"https://hooks.example/x?api_key=t-secret;format=json#f-secret":           "https://hooks.example/x?api_key=***;format=json",
		"https://hooks.example/x?bot_token=t-secret&sig=t-secret&x-amz-x=1":       "https://hooks.example/x?bot_token=***&sig=***&x-amz-x=1",
		"https://hooks.example/x?token=${HOOK_TOKEN}&q={query}":                   "https://hooks.example/x?token=${HOOK_TOKEN}&q={query}",
		"https://hooks.example/x?token=t-${HOOK}-secret":                          "https://hooks.example/x?token=***",
		"https://hooks.example/x?token=&page":                                     "https://hooks.example/x?token=&page",
		"https://example.com/app#/settings?tab=x":                                 "https://example.com/app",
		"https://tg.example/bot{token}/getMe?offset=1":                            "https://tg.example/bot{token}/getMe?offset=1",
		"${BASE}/v1?token=t-secret&api-version=2":                                 "${BASE}/v1?token=***&api-version=2",
		"${BASE}?key=t-secret#f-secret":                                           "${BASE}?key=***",
		"${HOST}:${PORT}/v1?format=json":                                          "${HOST}:${PORT}/v1?format=json",
		"PROXY=http://person:p-secret@proxy.example:3128/?auth=t-secret":          "PROXY=http://proxy.example:3128/?auth=***",
		`{"url":"https://h.example/x?api_key=t-secret"}`:                          `{"url":"https://h.example/x?api_key=***"}`,
		"curl https://example.com/x?token=t-secret&format=json":                   "curl https://example.com/x?token=***&format=json",
		`^https://(www\.)?example\.com/.*$`:                                       `^https://(www\.)?example\.com/.*$`,
		"${VAR}":                                                                  "${VAR}",
		"plain":                                                                   "plain",
		"https://person:p-secret@[::1]:8080/x?verbose=1":                          "https://[::1]:8080/x?verbose=1",
		"https://person:pa/ss-secret@example.com/x?q=1":                           "https://example.com/x?q=1",
		"https://example.com/search?q=a+b&client_secret=t-secret&access_token=xx": "https://example.com/search?q=a+b&client_secret=***&access_token=***",
	} {
		got := Keyless(config.Setting{}, text)
		if got != want {
			t.Errorf("Keyless(%q) = %q, want %q", text, got, want)
		}
		if strings.Contains(got, "-secret") {
			t.Errorf("Keyless(%q) = %q still holds the password", text, got)
		}
	}
}

// TestSaidSaysEachItemAsKeylessDoes verifies that Said says a list of texts item by item, an address without its password and a
// pattern whole, so items that, joined, parse as one address or as none are each said as they would be alone; and that a list of
// records, a table and a secret are said as Say says them.
func TestSaidSaysEachItemAsKeylessDoes(t *testing.T) {
	list := config.Setting{Key: "net.mirrors", Default: []string{}}
	items := []any{"https://person:p-secret@one.example/a?token=t-secret", `^https://(www\.)?two\.example/.*$`, "plain"}
	if got, want := Said(list, items), `https://one.example/a?token=***, ^https://(www\.)?two\.example/.*$, plain`; got != want {
		t.Errorf("Said(list) = %q, want %q", got, want)
	}
	if got := Said(list, []string{"https://person:p-secret@one.example/a", "https://two.example"}); got != "https://one.example/a, https://two.example" {
		t.Errorf("Said([]string) = %q", got)
	}
	text := config.Setting{Key: "net.address", Default: ""}
	if got := Said(text, "https://person:p-secret@one.example/a#f"); got != "https://one.example/a" {
		t.Errorf("Said(text) = %q", got)
	}
	secret := config.Setting{Key: "net.token", Default: "", Secret: true}
	if got := Said(secret, "https://person:p-secret@one.example/a"); got != config.Hidden {
		t.Errorf("Said(secret) = %q, want %q", got, config.Hidden)
	}
	if got := Said(secret, "${NET_TOKEN}"); got != "${NET_TOKEN}" {
		t.Errorf("Said(secret reference) = %q", got)
	}
	records := config.Setting{Key: "net.servers", Default: []any{}, Entry: &config.Entry{Noun: "server", Fields: []config.Setting{
		{Key: "address", Default: ""},
	}}}
	if got := Said(records, []any{map[string]any{"address": "https://person:p-secret@one.example"}}); strings.Contains(got, "secret") ||
		!strings.Contains(got, "1") {
		t.Errorf("Said(records) = %q, want a count", got)
	}
	table := config.Setting{Key: "net.hosts", Default: map[string]any{}}
	if got := Said(table, map[string]any{"one": "https://person:p-secret@one.example"}); strings.Contains(got, "secret") ||
		!strings.Contains(got, "1") {
		t.Errorf("Said(table) = %q, want a count", got)
	}
}

// TestSaidLeavesTheProgramsOwnTextAlone verifies that Said hands a setting's default, and the text Say writes itself, to no redactor:
// they are the program's own text and hold nothing of a person's, and ConfigService says every setting in every List, so redacting
// them cost each List several times what saying them does. A profile that holds the same text as a secret shows that no redactor ran.
func TestSaidLeavesTheProgramsOwnTextAlone(t *testing.T) {
	const address = "https://catalog.example/v1/query"
	redact.Publish("said-test", "env", map[string]string{"CATALOG_API_KEY": address, "MODE_API_KEY": "Careful mode", "LIMIT_API_KEY": "2,048 tokens"}, 0)
	t.Cleanup(func() { redact.Publish("said-test", "env", nil, 0) })
	if got := Keyless(config.Setting{}, address); got == address {
		t.Fatalf("Keyless(%q) = %q, want the profile's secret masked", address, got)
	}
	catalog := config.Setting{Key: "net.catalog", Default: address}
	mode := config.Setting{Key: "net.mode", Default: "quick", Options: config.Options(config.Option{Value: "quick", Title: "Quick"},
		config.Option{Value: "careful", Title: "Careful mode"})}
	limit := config.Setting{Key: "net.limit", Default: 0, Counts: "tokens"}
	for _, c := range []struct {
		setting config.Setting
		value   any
		want    string
	}{{catalog, address, address}, {mode, "careful", "Careful mode"}, {limit, 2048, "2,048 tokens"}} {
		if got := Said(c.setting, c.value); got != c.want {
			t.Errorf("Said(%s, %v) = %q, want %q", c.setting.Key, c.value, got, c.want)
		}
	}
}

// TestSaidLooksInWhatAPersonWrote verifies that Said leaves alone only the text Say writes itself (On or Off, a count with its unit, a
// length of time, a choice's title), and still says as Keyless does any text a person wrote that Say hands back as written: a number
// or a length of time that is neither, a choice that is none of its options, a list of texts written as one text, a reference.
func TestSaidLooksInWhatAPersonWrote(t *testing.T) {
	const address = "https://person:p-secret@one.example/a?token=t-secret"
	choice := config.Setting{Key: "net.mode", Default: "fast", Options: config.Options(config.Option{Value: "fast", Title: "Fast"})}
	for _, c := range []struct {
		setting config.Setting
		value   any
		want    string
	}{
		{config.Setting{Key: "net.on", Default: false}, true, "On"},
		{config.Setting{Key: "net.port", Default: 0, Counts: config.Plain}, 8080, "8080"},
		{config.Setting{Key: "net.limit", Default: 0, Counts: "tokens"}, 2048, "2,048 tokens"},
		{config.Setting{Key: "net.wait", Default: time.Duration(0), Unit: time.Second}, 90, "90 seconds"},
		{choice, "fast", "Fast"},
		{config.Setting{Key: "net.port", Default: 0}, address, "https://one.example/a?token=***"},
		{config.Setting{Key: "net.wait", Default: time.Duration(0)}, " " + address + " ", "https://one.example/a?token=***"},
		{choice, address, "https://one.example/a?token=***"},
		{config.Setting{Key: "net.mirrors", Default: []string{}}, "plain " + address, "plain, https://one.example/a?token=***"},
		{config.Setting{Key: "net.on", Default: false}, "${NET_ON}", "${NET_ON}"},
		// Say says any text that holds a reference as written, whatever the setting's kind, so it is a person's text: a table, a list
		// of records or a toggle written as such a text is said as Keyless says it.
		{config.Setting{Key: "net.hosts", Default: map[string]any{}}, "${NET_HOST} " + address,
			"${NET_HOST} https://***:***@one.example/a?token=***"},
		{config.Setting{Key: "net.servers", Default: []any{}, Entry: &config.Entry{Noun: "server", Fields: []config.Setting{
			{Key: "address", Default: ""}}}}, address + "&v=${NET_V}", "https://one.example/a?token=***&v=${NET_V}"},
		{config.Setting{Key: "net.on", Default: false}, address + "&v=${NET_V}", "https://one.example/a?token=***&v=${NET_V}"},
	} {
		got := Said(c.setting, c.value)
		if got != c.want || strings.Contains(got, "secret") {
			t.Errorf("Said(%s, %v) = %q, want %q", c.setting.Key, c.value, got, c.want)
		}
	}
}

// TestAddressPartsAreCutWhereAClientReadsThem verifies the parts of an address each rule reads: a password holding an "@" ends at the
// last "@" of the authority; a dozen references stay apart, each written back where it stood; a parameter's name is judged as written,
// references and all; a path segment of 32 or more characters is masked after a reference that stands for the scheme and host too, a
// reference there is followed by a port only when digits follow its ":", and a reference in its query is kept; and a pattern still
// loses a password redact recognizes in it.
func TestAddressPartsAreCutWhereAClientReadsThem(t *testing.T) {
	for text, want := range map[string][2]string{
		"https://person:p@ss@example.com/x": {"https://example.com/x", "https://example.com/x"},
		"${SCHEME}://${USER}:${PASS}@${HOST}:${PORT}/${A}/${B}/${C}/${D}/${E}/${F}?${G}=${H}": {
			"${SCHEME}://${HOST}:${PORT}/${A}/${B}/${C}/${D}/${E}/${F}", "${SCHEME}://${HOST}:${PORT}/${A}/${B}/${C}/${D}/${E}/${F}?${G}=${H}"},
		"https://hooks.example/x?${PREFIX}apikey=t-secret": {"https://hooks.example/x", "https://hooks.example/x?${PREFIX}apikey=***"},
		"${BASE}/abcdefghijklmnopqrstuvwxyz0123456789?x=1": {"${BASE}/***", "${BASE}/***?x=1"},
		"${HOST}:abc?x=1":                               {"${HOST}:abc?x=1", "${HOST}:abc?x=1"},
		"${BASE}/v1?token=${TOKEN}&format=json":         {"${BASE}/v1", "${BASE}/v1?token=${TOKEN}&format=json"},
		`https?://person:p-secret-long@example\.com/.*`: {`https?://person:***@example\.com/.*`, `https?://person:***@example\.com/.*`},
	} {
		if got := Addressless(config.Setting{}, text); got != want[0] {
			t.Errorf("Addressless(%q) = %q, want %q", text, got, want[0])
		}
		if got := Keyless(config.Setting{}, text); got != want[1] {
			t.Errorf("Keyless(%q) = %q, want %q", text, got, want[1])
		}
	}
}

// TestALongPathSegmentIsMaskedUniformly verifies uniform rune-based segment masking across Shown, Addressless, and Keyless, content
// digest exemptions, and regression cases for malformed URLs with passwords and query "@" characters.
func TestALongPathSegmentIsMaskedUniformly(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for text, want := range map[string][2]string{
		"https://graph.microsoft.com/User.Read openid profile email": {"https://graph.microsoft.com/User.Read openid profile email",
			"https://graph.microsoft.com/User.Read openid profile email"},
		"https://ja.example.org/wiki/日本語の記事の名前":                {"https://ja.example.org/wiki/日本語の記事の名前", "https://ja.example.org/wiki/日本語の記事の名前"},
		"https://example.org/a b/Go_(programming_languages)xy": {"https://example.org/a b/Go_(programming_languages)xy", "https://example.org/a b/Go_(programming_languages)xy"},
		"https://example.org/wiki/Go_(programming_languages)xy": {"https://example.org/wiki/Go_(programming_languages)xy",
			"https://example.org/wiki/Go_(programming_languages)xy"},
		"docker://ghcr.io/org/sandbox@" + digest: {"docker://ghcr.io/org/sandbox@" + digest, "docker://ghcr.io/org/sandbox@" + digest},
		"https://registry.example.com/v2/org/sandbox/blobs/" + digest: {"https://registry.example.com/v2/org/sandbox/blobs/" + digest,
			"https://registry.example.com/v2/org/sandbox/blobs/" + digest},
		"https://hooks.example.com/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": {"https://hooks.example.com/***",
			"https://hooks.example.com/***"},
		"https://hooks.example.com/sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdefXY": {"https://hooks.example.com/***",
			"https://hooks.example.com/***"},
		"https://example.org/a b/" + strings.Repeat("%41", 11): {"https://example.org/a b/***", "https://example.org/a b/***"},
		"${BASE}/日本語の記事の名前?x=1":                                {"${BASE}/日本語の記事の名前", "${BASE}/日本語の記事の名前?x=1"},
		"https://example.org/wiki/Go_(lang)/abcdefghijklmnopqrstuvwxyz0123456789|x": {"https://example.org/wiki/Go_(lang)/***",
			"https://example.org/wiki/Go_(lang)/***"},
		// Regression: malformed URL with "/" in password and regex metacharacter "$" must still strip credentials.
		"https://person:pa/ss-secret@example.com/x$": {"https://example.com/x$", "https://example.com/x$"},
		// Regression: malformed URL with "@" in query must keep host, path, and non-secret query intact.
		"https://person:p-secret@exa%mple.com/x?email=a@b.com": {"https://exa%mple.com/x", "https://exa%mple.com/x?email=a@b.com"},
	} {
		if got := Addressless(config.Setting{}, text); got != want[0] {
			t.Errorf("Addressless(%q) = %q, want %q", text, got, want[0])
		}
		if got := Shown(text); got != want[0] {
			t.Errorf("Shown(%q) = %q, want %q", text, got, want[0])
		}
		if got := Keyless(config.Setting{}, text); got != want[1] {
			t.Errorf("Keyless(%q) = %q, want %q", text, got, want[1])
		}
	}
	image := config.Setting{Key: "terminal.image", Default: "docker://localhost/sandbox:desktop"}
	if text := "docker://ghcr.io/org/sandbox@" + digest; Said(image, text) != text {
		t.Errorf("Said(image, %q) = %q, want it whole", text, Said(image, text))
	}
}

// TestSaidSaysListsAndSecretsAsSayDoes verifies how Said takes a list and a secret apart: an empty item is left out; a list written as
// one text that holds a reference is one text, as Say says it; a list of texts is said item by item, so items that, said as one text,
// would hide each other's credentials in one query are each said alone; and a secret is said as Say says it, masked or as its
// reference, also a secret list written as one text.
func TestSaidSaysListsAndSecretsAsSayDoes(t *testing.T) {
	list := config.Setting{Key: "net.mirrors", Default: []string{}}
	if got := Said(list, []any{"one.example", "", "two.example"}); got != "one.example, two.example" {
		t.Errorf("Said(list with an empty item) = %q", got)
	}
	if got, want := Said(list, "${MIRROR} https://person:p-secret@two.example"), "${MIRROR} https://***:***@two.example"; got != want {
		t.Errorf("Said(list as one text with a reference) = %q, want %q", got, want)
	}
	if got, want := Said(list, []string{"https://two.example?token=t-secret-x", "https://person:p-secret@one.example"}),
		"https://two.example?token=***, https://one.example"; got != want {
		t.Errorf("Said([]string) = %q, want %q", got, want)
	}
	secrets := config.Setting{Key: "net.tokens", Default: []string{}, Secret: true}
	for value, want := range map[string]string{"t-secret-a t-secret-b": config.Hidden, "${NET_TOKENS}": "${NET_TOKENS}", "": ""} {
		if got := Said(secrets, value); got != want {
			t.Errorf("Said(secret list, %q) = %q, want %q", value, got, want)
		}
	}
	if got := Said(secrets, []string{"t-secret-a"}); strings.Contains(got, "secret") {
		t.Errorf("Said(secret list, []string) = %q", got)
	}
}
