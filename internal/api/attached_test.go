package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

type checkingBot struct {
	*mockBots
	host   *API
	active int
}

func (b *checkingBot) BotTurn(context.Context, *config.Config, string, string, tools.Author, time.Duration) (BotReceipt, bool, error) {
	b.active, _ = b.host.Attached()
	return BotReceipt{Status: BotSettled}, true, nil
}

func TestBotDeliveryKeepsTheAPIActive(t *testing.T) {
	a, cfg, _, _ := answering(t)
	bot := &checkingBot{mockBots: &mockBots{}, host: a}
	a.Register(bot)
	started := time.Now()
	if _, _, ours, err := a.botAdmit(t.Context(), cfg, "bot", asking{text: "Hello"}, botWait); err != nil || !ours {
		t.Fatalf("Bot delivery returned %v, %v", ours, err)
	}
	if active, last := a.Attached(); bot.active < 1 || active != 0 || last.Before(started) {
		t.Fatalf("active during delivery = %d, after = %d, last activity = %v", bot.active, active, last)
	}
}

func TestChatCompletionsCountOnceInAttached(t *testing.T) {
	for _, stream := range []bool{true, false} {
		name := "buffered"
		if stream {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			a, _, agent, at := answering(t)
			hold := make(chan struct{})
			agent.mu.Lock()
			agent.hold = hold
			agent.mu.Unlock()

			payload, err := json.Marshal(map[string]any{
				"stream":   stream,
				"messages": talk("user", "hello "+name),
			})
			if err != nil {
				t.Fatal(err)
			}

			started := time.Now()
			done := make(chan error, 1)
			go func() {
				resp, err := http.Post(at+"/v1/chat/completions", "application/json", bytes.NewReader(payload))
				if err != nil {
					done <- err
					return
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					done <- &failure{Status: resp.StatusCode, Message: resp.Status + ": " + string(bytes.TrimSpace(body))}
					return
				}
				done <- nil
			}()

			// The turn has started once the agent is driven. A request that ends before that never started one, and its own answer says
			// why, so it is reported at once instead of being waited on.
			for deadline := time.Now().Add(30 * time.Second); len(agent.runs()) == 0; time.Sleep(5 * time.Millisecond) {
				select {
				case err := <-done:
					close(hold)
					t.Fatalf("%s chat completion ended before its turn started: %v", name, err)
				default:
				}
				if time.Now().After(deadline) {
					close(hold)
					t.Fatal("timed out waiting for turn to start")
				}
			}

			activeDuring, _ := a.Attached()
			close(hold)
			if err := <-done; err != nil {
				t.Fatalf("chat completion failed: %v", err)
			}
			activeAfter, last := a.Attached()
			if activeDuring != 1 {
				t.Fatalf("Attached() during %s chat completion = %d, want 1", name, activeDuring)
			}
			if activeAfter != 0 || last.Before(started) {
				t.Fatalf("Attached() after %s chat completion = (%d, %v), want (0, >= %v)", name, activeAfter, last, started)
			}
		})
	}
}
