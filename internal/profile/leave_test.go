package profile

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// A new profile leaves behind what the features name: the settings under each key from its config.yaml, in any case, and the lines of its
// .env that set their variables, all else kept as written. The titles said are of the features it held anything of. The launch profile's
// .env mirrored into a fresh one leaves those variables out too
func TestANewProfileLeavesBehindWhatTheFeaturesName(t *testing.T) {
	dir := t.TempDir()
	settings := "model:\n  default: some-model\ngateway:\n  Telegram:\n    token: abc\n    enabled: true\n  streaming: true\n"
	env := "# keys\nOPENAI_API_KEY=sk-1\nTELEGRAM_BOT_TOKEN=123:abc\nexport TELEGRAM_ALLOWED_USERS=\"1,2\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	left := []Left{
		{Title: "the chat app Telegram", Keys: []string{"gateway.telegram"}, Variables: []string{"TELEGRAM_BOT_TOKEN", "TELEGRAM_ALLOWED_USERS"}},
		{Title: "the chat app Slack", Keys: []string{"gateway.slack"}, Variables: []string{"SLACK_BOT_TOKEN"}},
	}
	gone, err := leave(dir, left)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gone, []string{"the chat app Telegram"}) {
		t.Fatalf("left behind %v, want only Telegram, which the profile held", gone)
	}
	kept, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if text := string(kept); strings.Contains(strings.ToLower(text), "telegram") || !strings.Contains(text, "some-model") ||
		!strings.Contains(text, "streaming: true") {
		t.Fatalf("the settings kept are:\n%s", text)
	}
	held, err := config.ReadDotenv(filepath.Join(dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || held["OPENAI_API_KEY"] != "sk-1" {
		t.Fatalf("the .env holds %v, want the OpenAI key alone", held)
	}
	launch, fresh := filepath.Join(dir, "launch"), filepath.Join(dir, "fresh")
	for _, folder := range []string{launch, fresh} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(launch, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	copied, err := mirrorKeys(launch, fresh, variables(left))
	if err != nil || !copied {
		t.Fatalf("the keys were not mirrored: %v", err)
	}
	mirrored, err := config.ReadDotenv(filepath.Join(fresh, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if len(mirrored) != 1 || mirrored["OPENAI_API_KEY"] != "sk-1" {
		t.Fatalf("the mirrored .env holds %v, want the OpenAI key alone", mirrored)
	}
}
