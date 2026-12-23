package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// triageLimit bounds one triage script run, and answerLimit already caps the toast it answers with.
const triageLimit = time.Minute

// triageVerb is what a gt:<verb>:<arg> button runs: a script in the profile's scripts/gmail-triage folder with the argument first, extra
// arguments, the label shown on success, and whether the card keeps its keyboard so further actions can stack.
type triageVerb struct {
	script string
	extra  []string
	done   string
	state  bool
}

// triageVerbs returns the map from gmail triage button verbs to their scripts.
var triageVerbs = sync.OnceValue(func() map[string]triageVerb {
	return map[string]triageVerb{
		"send":         {"send-draft.sh", nil, "✓ sent draft", false},
		"archive":      {"archive.sh", nil, "✓ archived", false},
		"draft":        {"draft-blank.sh", nil, "✓ drafted reply", false},
		"spam":         {"spam.sh", nil, "✓ marked spam", false},
		"mute":         {"mute-add.sh", []string{"email"}, "✓ muted", true},
		"mute-domain":  {"mute-add.sh", []string{"domain"}, "✓ muted domain", true},
		"trust":        {"trusted-ops-add.sh", []string{"email"}, "✓ trusted", true},
		"trust-domain": {"trusted-ops-add.sh", []string{"domain"}, "✓ trusted domain", true},
		"vip":          {"vip-add.sh", []string{"email"}, "✓ marked VIP", true},
		"vip-domain":   {"vip-add.sh", []string{"domain"}, "✓ marked VIP domain", true},
	}
})

// triage runs gmail triage buttons (gt:<verb>:<arg>) posted on Telegram cards by the user's own triage scripts.
type triage struct{}

// Platforms returns nil because triage registers no chat app.
func (triage) Platforms(*config.Config) []gateway.Platform { return nil }

// Actions returns the gmail triage button prefix.
func (triage) Actions() []string { return []string{"gt:"} }

// Act runs the script for a gmail triage button from an authorized user and appends the outcome to the card, keeping the keyboard for
// sticky sender rules and removing it after one-shot actions.
func (triage) Act(ctx context.Context, action gateway.Action) (string, error) {
	b, ok := action.Connection.(*bot)
	if !ok {
		return "", gateway.Refuse(errors.New("Gmail triage buttons work only on Telegram."))
	}
	parts := strings.SplitN(action.Press.Data, ":", 3)
	if len(parts) != 3 {
		return "Invalid gmail triage data.", nil
	}
	verb, arg := parts[1], parts[2]
	entry, known := triageVerbs()[verb]
	if !known {
		return "Unknown verb: " + verb, nil
	}
	cfg := b.link.Config
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), "scripts", "gmail-triage", entry.script)
	if _, err := os.Stat(path); err != nil {
		b.link.Log().Error().Str("script", path).Msg("Gmail triage script is missing")
		return "❌ " + entry.script + " missing", nil
	}
	running, cancel := context.WithTimeout(ctx, triageLimit)
	defer cancel()
	var env map[string]string
	if b.hosts.Terminal != nil {
		// A user script the agent can write runs with managed secrets filtered out, as automation scripts do.
		env = b.hosts.Terminal.ChildEnv(cfg, nil)
	}
	command, err := triageCommand(running, b.hosts, path, append([]string{arg}, entry.extra...), env)
	if err != nil {
		b.link.Log().Error().Str("verb", verb).Err(err).Msg("Gmail triage script cannot start")
		return fmt.Sprintf("❌ %s failed: %s", verb, strs.Head(err.Error(), 80)), nil
	}
	for name, value := range env {
		command.Env = append(command.Env, name+"="+value)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	label := entry.done
	// Kills the script and all child processes on timeout, while letting background processes continue if the script exits normally.
	tree := &proc.Tree{Lasting: true}
	command.Cancel = tree.Kill
	if err = tree.Start(command); err == nil {
		err = tree.Wait()
	}
	tree.Close()
	switch {
	case running.Err() == context.DeadlineExceeded:
		b.link.Log().Error().Str("verb", verb).Msg("Gmail triage script timed out")
		return "❌ " + verb + " timed out", nil
	case err != nil:
		detail := strings.TrimSpace(stderr.String())
		if lines := strings.Split(detail, "\n"); detail != "" {
			detail = lines[len(lines)-1]
		} else if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			detail = "exit " + strconv.Itoa(exit.ExitCode())
		} else {
			detail = err.Error()
		}
		b.link.Log().Error().Str("verb", verb).Str("stderr", strings.TrimSpace(stderr.String())).Err(err).Msg("Gmail triage script failed")
		return fmt.Sprintf("❌ %s failed: %s", verb, strs.Head(detail, 80)), nil
	}
	b.link.Log().Info().Str("verb", verb).Msg("Gmail triage action succeeded")
	b.triaged(ctx, action, label, entry.state)
	return label, nil
}

// triaged appends who ran which triage action to the card, removing its keyboard unless the verb keeps it.
func (b *bot) triaged(ctx context.Context, action gateway.Action, label string, keep bool) {
	b.mu.Lock()
	where, known := b.presses[action.Press.Token]
	b.mu.Unlock()
	number, err := strconv.ParseInt(action.Press.Message, 10, 64)
	if err != nil {
		return
	}
	text := ""
	if known {
		text = where.text
	}
	user := strs.Filled(action.From.Name, "User")
	params := map[string]any{"chat_id": b.target(action.Chat.ID), "message_id": number,
		"text": strings.TrimSpace(text + "\n— " + label + " by " + user)}
	if keep && known && len(where.markup) > 0 {
		params["reply_markup"] = where.markup
	} else {
		b.cards.forget(action.Chat.ID, number)
	}
	if err := b.call(ctx, "editMessageText", params, nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to mark the gmail triage card")
	}
}
