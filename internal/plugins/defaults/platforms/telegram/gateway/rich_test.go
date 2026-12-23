package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
)

const table = "Here it is:\n| Name | Age |\n|---|---|\n| Ann | 30 |\nDone\nfor now.\n\n```\na\nb\n```"

func TestRichReplies(t *testing.T) {
	api := &fake{t: t, refuse: map[string][]string{}}
	conn, _, link := set(t, api, map[string]any{telegramconfig.Rich: true})
	richer := conn.(gateway.Richer)
	ctx := context.Background()
	place := gateway.Chat{ID: "7", Kind: gateway.Direct, Thread: "5"}
	// Standard Markdown without rich-only elements falls back to HTML.
	if _, done, err := richer.Rich(ctx, place, "", "Just **words** here.", gateway.Outgoing{}); done || err != nil || len(api.of("sendRichMessage")) != 0 {
		t.Fatalf("plain reply: done=%v, err=%v", done, err)
	}
	// Tables use sendRichMessage with hard line breaks added outside code blocks and tables.
	api.mu.Lock()
	api.results = map[string]string{"sendRichMessage": `{"message_id":901,"chat":{"id":7}}`}
	api.mu.Unlock()
	sent, done, err := richer.Rich(ctx, place, "", table, gateway.Outgoing{Reply: "44", Silent: true})
	if err != nil || !done || len(sent.IDs) != 1 || sent.IDs[0] != "901" {
		t.Fatalf("Rich = %+v, done=%v, err=%v", sent, done, err)
	}
	made := api.of("sendRichMessage")[0].params
	rich, _ := made["rich_message"].(map[string]any)
	want := "Here it is:  \n| Name | Age |\n|---|---|\n| Ann | 30 |  \nDone  \nfor now.\n\n```\na\nb\n```"
	if rich["markdown"] != want || made["message_thread_id"] != float64(5) || made["disable_notification"] != true {
		t.Fatalf("rich_message = %q, params = %+v", rich["markdown"], made)
	}
	if reply, _ := made["reply_parameters"].(map[string]any); reply["message_id"] != float64(44) {
		t.Fatalf("reply_parameters = %+v", made["reply_parameters"])
	}
	// Editing an existing message replaces it with rich_message via editMessageText.
	if sent, done, err := richer.Rich(ctx, place, "880", "- [x] one\n- [ ] two", gateway.Outgoing{}); err != nil || !done || sent.IDs[0] != "880" {
		t.Fatalf("Rich edit = %+v, done=%v, err=%v", sent, done, err)
	}
	if edit := api.of("editMessageText"); len(edit) != 1 || edit[0].params["message_id"] != float64(880) || edit[0].params["text"] != nil {
		t.Fatalf("editMessageText calls = %+v", edit)
	}
	// Formulas inside <details> and CJK text (when RichCJK is false) fall back to standard HTML.
	for _, markdown := range []string{"<details>\n<summary>Proof</summary>\n$$x^2$$\n</details>", "| 名前 | 年 |\n|---|---|\n| 太郎 | 3 |"} {
		if _, done, _ := richer.Rich(ctx, place, "", markdown, gateway.Outgoing{}); done {
			t.Fatalf("%q unexpectedly sent as rich message", markdown)
		}
	}
	if err := link.Config.Set(telegramconfig.RichCJK, true); err != nil {
		t.Fatal(err)
	}
	if _, done, _ := richer.Rich(ctx, place, "", "| 名前 | 年 |\n|---|---|\n| 太郎 | 3 |", gateway.Outgoing{}); !done {
		t.Fatal("CJK text with RichCJK=true was not sent as rich message")
	}
	// Bad-request payloads fall back to HTML; unsupported method latches plain mode for subsequent calls.
	api.mu.Lock()
	api.refuse["sendRichMessage"] = []string{`{"ok":false,"error_code":400,"description":"Bad Request: can't parse rich message"}`,
		`{"ok":false,"error_code":404,"description":"Not Found: method not found"}`}
	api.mu.Unlock()
	before := len(api.of("sendRichMessage"))
	for range 3 {
		if _, done, err := richer.Rich(ctx, place, "", table, gateway.Outgoing{}); done || err != nil {
			t.Fatalf("refused rich message: done=%v, err=%v", done, err)
		}
	}
	if got := len(api.of("sendRichMessage")) - before; got != 2 {
		t.Fatalf("sendRichMessage attempts = %d after 404, want 2", got)
	}
}

func TestRichDraftsAndWhatARichMessageSaid(t *testing.T) {
	api := &fake{t: t, results: map[string]string{"sendRichMessage": `{"message_id":901,"chat":{"id":7}}`}, updates: nil}
	conn, heard, link := set(t, api, map[string]any{telegramconfig.Rich: true})
	ctx := context.Background()
	place := gateway.Chat{ID: "7", Kind: gateway.Direct}
	drafter := conn.(gateway.RichDrafter)
	// Rich drafts require RichDrafts=true.
	if drafter.DraftRich(ctx, place, table) {
		t.Fatal("DraftRich succeeded with RichDrafts=false")
	}
	if err := link.Config.Set(telegramconfig.RichDrafts, true); err != nil {
		t.Fatal(err)
	}
	if !drafter.DraftRich(ctx, place, table) || drafter.DraftRich(ctx, place, "plain words") {
		t.Fatal("DraftRich behavior mismatch")
	}
	draft := api.of("sendRichMessageDraft")
	if len(draft) != 1 || draft[0].params["can_stop"] != true || draft[0].params["draft_id"] == float64(0) {
		t.Fatalf("sendRichMessageDraft calls = %+v", draft)
	}
	plain := conn.(gateway.Drafter)
	if err := plain.Draft(ctx, place, "words"); err != nil || api.of("sendMessageDraft")[0].params["draft_id"] != draft[0].params["draft_id"] {
		t.Fatalf("draft ID mismatch between rich and plain drafts: %v", err)
	}
	// Replies to rich messages populate Quote.Text from the stored rich message text.
	if _, done, err := conn.(gateway.Richer).Rich(ctx, place, "", table, gateway.Outgoing{}); !done || err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	api.updates = []map[string]any{{"update_id": 1, "message": map[string]any{"message_id": 950, "text": "what about Ann",
		"chat": map[string]any{"id": 7, "type": "private"}, "from": map[string]any{"id": 7, "first_name": "Ann"},
		"reply_to_message": map[string]any{"message_id": 901, "chat": map[string]any{"id": 7}, "from": map[string]any{"id": 42, "is_bot": true}}}}}
	api.mu.Unlock()
	if got := heard.Next(t); got.Reply == nil || !got.Reply.Own || !strings.Contains(got.Reply.Text, "| Ann | 30 |") {
		t.Fatalf("reply quote = %+v", got.Reply)
	}
	// HintOf includes rich formatting guidance only when Rich is enabled.
	platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) })
	if !strings.Contains(platform.HintOf(link.Config), "pipe tables") || strings.Contains(platform.Hint, "pipe tables") {
		t.Fatal("HintOf did not follow Rich setting")
	}
}

// TestTextPatterns verifies menu names, dash swaps, LaTeX macros outside addresses, leading handles, HTML stripping, reaction swaps,
// triage verbs, and the table and details checks.
func TestTextPatterns(t *testing.T) {
	for raw, want := range map[string]string{"Deploy--Now": "deploy_now", "_x_": "x", "café": "", "status": "status"} {
		if got := menuName(raw); got != want {
			t.Errorf("menuName(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := dashes().Replace("a \u2013 b \u2014 c \u2212 d \u2012 e \u2015 f"); got != "a - b - c - d - e - f" {
		t.Errorf("dashes().Replace = %q, want a - b - c - d - e - f", got)
	}
	for markdown, want := range map[string]string{
		`x \to y see https://example.com/?q=\to`: `x → y see https://example.com/?q=\to`,
		`$x \leq y$`:                             "x ≤ y",
		`C:\in stays`:                            `C:\in stays`,
	} {
		if got := latexPlain(markdown); got != want {
			t.Errorf("latexPlain(%q) = %q, want %q", markdown, got, want)
		}
	}
	if got := strings.Join(leadingHandles("@OtherBot, @icebot hi @third", nil, nil), " "); got != "otherbot icebot" {
		t.Errorf("leadingHandles = %q, want otherbot icebot", got)
	}
	for handle, want := range map[string]bool{"otherbot": true, "helper_bot": true, "bot": false, "robotics": false} {
		if got := botLike().MatchString(handle); got != want {
			t.Errorf("botLike().MatchString(%q) = %t, want %t", handle, got, want)
		}
	}
	if got := bare(`<b>Hi</b> <a href="https://example.com">docs</a> &amp; <a href="tg://user?id=1">Ann</a>`); got !=
		"Hi docs (https://example.com) & Ann" {
		t.Errorf("bare = %q", got)
	}
	if swapped := nearest(); len(swapped) != 7 || swapped["✅"] != "👍" || swapped["❌"] != "👎" || swapped["🤖"] != "👾" {
		t.Errorf("nearest() = %v", swapped)
	}
	verbs := triageVerbs()
	if mute, ok := verbs["mute-domain"]; len(verbs) != 10 || !ok || mute.script != "mute-add.sh" || len(mute.extra) != 1 ||
		mute.extra[0] != "domain" || !mute.state {
		t.Errorf("triageVerbs() = %v", verbs)
	}
	if !telegramHTML().TableRows || telegramHTML().Bold("x") != "<b>x</b>" {
		t.Error("telegramHTML() lost its row tables or its HTML bold")
	}
	if !startsTable([]string{"| a | b |", "|---|---|"}, 0) || !startsTable([]string{"a | b", "---|---"}, 0) ||
		startsTable([]string{"plain"}, 0) {
		t.Error("startsTable misread a pipe row, a header with its rule, or plain text")
	}
	if !detailsBalanced("<details><summary>a</summary>b</details>") || detailsBalanced("<DETAILS>open") {
		t.Error("detailsBalanced misread a closed or an open <details> element")
	}
	if !needsRich("- [ ] task") || !needsRich("a | b\n---|---") || needsRich("plain **words**") {
		t.Error("needsRich misread a task list, a table, or plain Markdown")
	}
}
