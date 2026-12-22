package surface

import (
	"slices"
	"testing"
)

// TestClassification pins the exact set each question accepts, so a surface never counts as a client for one subsystem and as a chat
// platform for another by accident.
func TestClassification(t *testing.T) {
	// Each surface the test classifies: the named constants, no surface, odd spellings, and chat platforms.
	every := []string{"", "  ", TUI, "TUI", Web, " Web ", Webapp, Desktop, GUI, Mobile, Local, CLI, Oneshot, ACP, Subagent, APIServer,
		Gateway, Cron, Webhook, MSGraphWebhook, Codex, Kanban, Tool, MCP, "voice-live", "telegram", "discord", "slack"}
	clients := []string{TUI, "TUI", Web, " Web ", Webapp, Desktop, GUI, Mobile, Local}
	own := slices.Concat(clients, []string{CLI, Oneshot})
	local := slices.Concat([]string{"", "  "}, own)
	direct := slices.Concat(local, []string{ACP})
	cases := []struct {
		name string
		is   func(string) bool
		want []string
	}{
		{"IsInteractive", IsInteractive, clients},
		{"IsOwn", IsOwn, own},
		{"IsLocal", IsLocal, local},
		{"IsDirect", IsDirect, direct},
		{"IsNative", IsNative, slices.Concat(direct, []string{Subagent})},
		{"IsTyped", IsTyped, slices.Concat([]string{"", "  "}, clients, []string{CLI, ACP})},
		{"IsAttended", IsAttended, slices.Concat(clients, []string{CLI, ACP, Subagent, APIServer})},
		{"IsNonMessaging", IsNonMessaging, slices.Concat(local, []string{ACP, Subagent, APIServer, Gateway, Webhook, MSGraphWebhook,
			Codex, Kanban, Tool})},
		{"IsReclaimable", IsReclaimable, slices.Concat([]string{"", "  "}, clients, []string{CLI})},
		{"IsScheduled", IsScheduled, []string{Cron}},
		{"IsUnattended", IsUnattended, []string{Webhook, MSGraphWebhook, APIServer, Kanban}},
		{"IsBlind", IsBlind, []string{Webhook, MSGraphWebhook}},
		{"IsRequest", IsRequest, []string{APIServer, MCP}},
	}
	for _, tc := range cases {
		for _, s := range every {
			if got, want := tc.is(s), slices.Contains(tc.want, s); got != want {
				t.Errorf("%s(%q) = %v, want %v", tc.name, s, got, want)
			}
		}
	}
	for _, s := range Direct() {
		if s == "" || !IsDirect(s) {
			t.Errorf("Direct() lists %q, which IsDirect does not accept as a named surface", s)
		}
	}
	for _, s := range every {
		if named := Normalize(s); named != "" && IsDirect(s) && !slices.Contains(Direct(), named) {
			t.Errorf("Direct() leaves out %q, which IsDirect accepts", named)
		}
	}
}

// TestReservedKeepsChatPlatformsOffOtherSurfaces verifies that every surface this package names for something other than a chat
// platform is reserved, so a chat platform can never take a name that a question here answers as a client, an editor or a source.
func TestReservedKeepsChatPlatformsOffOtherSurfaces(t *testing.T) {
	named := []string{"", "  ", TUI, " Web ", Webapp, Desktop, GUI, Mobile, Local, CLI, Oneshot, ACP, Subagent, APIServer, Gateway, Cron,
		Webhook, MSGraphWebhook, Codex, Kanban, Tool, MCP, API, Background, Batch, Bots, Curator, Heartbeat, Loop, MemoryReview,
		GatewayHygiene}
	for _, s := range named {
		if !Reserved(s) {
			t.Errorf("Reserved(%q) = false, want true", s)
		}
	}
	for _, chat := range []string{"telegram", "discord", "slack", "matrix", A2A} {
		if Reserved(chat) {
			t.Errorf("Reserved(%q) = true, want false for a chat platform", chat)
		}
	}
	// Whatever a question here treats as icebath's own, direct, native, attended, reclaimable or without a chat is reserved.
	for _, s := range append(named, "telegram", A2A, "voice-live") {
		privileged := IsLocal(s) || IsDirect(s) || IsNative(s) || IsTyped(s) || IsAttended(s) || IsNonMessaging(s) || IsReclaimable(s) ||
			IsOwn(s) || IsInteractive(s) || IsRequest(s) || IsUnattended(s) || IsScheduled(s)
		if privileged && !Reserved(s) {
			t.Errorf("%q is classified as no chat platform but is not reserved", s)
		}
	}
}

func TestKindAndSame(t *testing.T) {
	kinds := map[string]string{TUI: TUI, "TUI": TUI, Web: Webapp, " WebApp ": Webapp, Desktop: Desktop, GUI: Desktop, Mobile: Mobile,
		CLI: CLI, Oneshot: CLI, Local: "", "": "", ACP: "", "telegram": ""}
	for s, want := range kinds {
		if got := Kind(s); got != want {
			t.Errorf("Kind(%q) = %q, want %q", s, got, want)
		}
	}
	for _, kind := range Kinds() {
		if !IsKind(kind) || Kind(kind) != kind {
			t.Errorf("client kind %q is not the surface of the same name", kind)
		}
	}
	if IsKind("") || IsKind("web") || IsKind("telegram") {
		t.Error("IsKind accepts a name that is no client kind")
	}
	same := [][2]string{{TUI, " tui "}, {Web, Webapp}, {GUI, Desktop}, {CLI, Oneshot}, {"Telegram", "telegram"}}
	for _, pair := range same {
		if !Same(pair[0], pair[1]) || !Same(pair[1], pair[0]) {
			t.Errorf("Same(%q, %q) = false, want true", pair[0], pair[1])
		}
	}
	different := [][2]string{{"", ""}, {TUI, ""}, {TUI, CLI}, {Web, Desktop}, {"telegram", "discord"}, {ACP, CLI}}
	for _, pair := range different {
		if Same(pair[0], pair[1]) {
			t.Errorf("Same(%q, %q) = true, want false", pair[0], pair[1])
		}
	}
	if !Among([]string{"telegram", CLI}, Oneshot) || Among([]string{"telegram", CLI}, TUI) || Among(nil, TUI) {
		t.Error("Among does not match a surface against a list by Same")
	}
}

func TestClient(t *testing.T) {
	cases := []struct {
		client Client
		of     string
	}{
		{Client{Surface: TUI}, TUI},
		{Client{Surface: Web}, Webapp},
		{Client{Surface: TUI, Kind: Webapp}, Webapp},
		// A kind that is none of Kinds was never declared, so the surface decides.
		{Client{Surface: Desktop, Kind: "toaster"}, Desktop},
		{Client{Surface: "telegram"}, ""},
		{Client{}, ""},
	}
	for _, tc := range cases {
		if got := tc.client.Of(); got != tc.of {
			t.Errorf("%+v.Of() = %q, want %q", tc.client, got, tc.of)
		}
	}
	if !(Client{}).Unnamed() || !(Client{Surface: "  "}).Unnamed() || (Client{Surface: TUI}).Unnamed() {
		t.Error("Unnamed does not tell a caller with no surface from one with a surface")
	}
	declared := Client{Features: []string{"action.redraw"}}
	if !declared.Has("action.redraw") || declared.Has("action.copy") || (Client{}).Has("") {
		t.Error("Has does not report exactly the declared features")
	}
	// A session is recorded under the surface its maker named, else the kind its window declared, else Unstated, which is no terminal.
	stamps := []struct {
		client Client
		want   string
	}{
		{Client{}, Local},
		{Client{Surface: " ACP "}, ACP},
		{Client{Kind: Desktop}, Desktop},
		{Client{Kind: "toaster"}, Local},
		{Client{Surface: Cron, Kind: Mobile}, Cron},
	}
	for _, tc := range stamps {
		if got := tc.client.Stamp(); got != tc.want {
			t.Errorf("%+v.Stamp() = %q, want %q", tc.client, got, tc.want)
		}
	}
	if Unstated != Local || IsKind(Unstated) || Kind(Unstated) != "" {
		t.Errorf("Unstated = %q, want the surface of a client that names no kind", Unstated)
	}
	for _, kind := range Kinds() {
		if Said(kind) == kind {
			t.Errorf("Said(%q) has no words for the kind", kind)
		}
	}
}
