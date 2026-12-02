package gateway

import (
	"context"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
)

func TestDraftsAndTheirStopButton(t *testing.T) {
	api := &fake{t: t, refuse: map[string][]string{}, updates: []map[string]any{{"update_id": 1, "stopped_message_generation": map[string]any{
		"chat": map[string]any{"id": 7, "type": "private", "first_name": "Ann"}, "draft_id": 5}}}}
	conn, heard, _ := connected(t, api)
	// The press of the button of a draft arrives as the person stopping the reply, in the chat that is theirs
	stopped := heard.Next(t)
	if !stopped.Stop || stopped.Chat.ID != "7" || stopped.Chat.Kind != gateway.Direct || stopped.From.ID != "7" || stopped.From.Name != "Ann" {
		t.Fatalf("heard %+v", stopped)
	}
	drafter, ok := conn.(gateway.Drafter)
	if !ok {
		t.Fatal("the bot shows no drafts")
	}
	place := gateway.Chat{ID: "7", Kind: gateway.Direct}
	for _, text := range []string{"Half a", "Half a reply"} {
		if err := drafter.Draft(context.Background(), place, text); err != nil {
			t.Fatal(err)
		}
	}
	drafts := api.of("sendMessageDraft")
	if len(drafts) != 2 || drafts[1].params["text"] != "Half a reply" || drafts[0].params["chat_id"] != float64(7) || drafts[0].params["can_stop"] != true {
		t.Fatalf("drafts %+v", drafts)
	}
	// One number for the drafts of a chat, never zero, so Telegram changes the draft smoothly
	if id, _ := drafts[0].params["draft_id"].(float64); id == 0 || id != drafts[1].params["draft_id"] {
		t.Fatalf("draft numbers %v and %v", drafts[0].params["draft_id"], drafts[1].params["draft_id"])
	}
	polled := api.of("getUpdates")
	if allowed, _ := polled[0].params["allowed_updates"].([]any); len(allowed) != 12 || allowed[5] != "stopped_message_generation" || allowed[1] != "edited_message" {
		t.Fatalf("asked for %v", polled[0].params["allowed_updates"])
	}
}
