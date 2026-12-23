package hooks

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
)

// A person who opens a local session in a client is asked, through the approval prompts of that session, to approve each shell hook
// and hook folder of the profile that waits for approval, as a hook added or changed elsewhere would otherwise stay off without their
// knowing. Each is asked once until the hook settings change, a folder changes, or the server restarts. An unanswered prompt is asked
// again when a session opens next. Nothing is asked in safe mode, while automatic approval is on, or when no client in the session
// answers approval prompts.

// Choices a person opening a session has for a hook or hook folder waiting for approval.
var consentChoices = []approvals.Choice{
	{Value: approvals.Always, Label: "Allow"},
	{Value: approvals.Once, Label: "Allow until the server restarts"},
	{Value: approvals.Deny, Label: "Not now"},
}

// waiting is a shell hook or hook folder a person opening a session is asked to approve.
type waiting struct {
	spec   Spec
	folder Folder
	// hook is true for a shell hook, false for a hook folder.
	hook bool
}

// choosing builds the approval prompt for w.
func (w waiting) choosing() approvals.Choosing {
	trust := " The command runs with your user account privileges. Approve only commands you trust."
	if w.hook {
		return approvals.Choosing{Title: "Approve a shell hook", Subject: w.spec.Written, Key: "shell-hook:" + w.spec.Event + ":" + w.spec.Written,
			Detail: "This shell hook runs whenever " + title(w.spec.Event) + " (" + w.spec.Event + ") fires." + trust, Choices: consentChoices}
	}
	f := w.folder
	var events []string
	for _, event := range f.Folder.Events {
		events = append(events, event.Name)
	}
	said := "Hook folder " + f.Base + " runs when its events fire."
	if f.Changed {
		said = "Hook folder " + f.Base + " changed after you approved it, so it does not run until you approve it again."
	}
	return approvals.Choosing{Title: "Approve a hook folder", Subject: f.Dir, Key: "hook-folder:" + f.Dir,
		Detail: said + " Events: " + strings.Join(events, ", ") + ". Command: " + f.Folder.Command + "." + trust, Choices: consentChoices}
}

// consent returns the on_session_open callback that asks about the hooks and hook folders of cfg's profile that wait for approval and
// were not asked about yet, or nothing when there are none or no approvals host is set.
func (r *Registrant) consent(cfg *config.Config) []hooks.Hook {
	if r.approvals == nil || len(r.unasked(cfg, false)) == 0 {
		return nil
	}
	return []hooks.Hook{{Point: hooks.SessionOpen, Name: "shell_hook_consent", Owner: "shellhooks",
		Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			opened, ok := event.(hooks.SessionOpened)
			if !ok || cfg.Away() != nil {
				return nil, nil
			}
			r.ask(ctx, cfg, opened)
			return nil, nil
		}}}
}

// unasked returns the hooks and hook folders of cfg's profile that wait for approval and were not asked about since the hook settings
// were last read as they are now, and marks them asked when mark is set. It reads only what the hook callbacks read, so it adds no file
// reads to an event firing.
func (r *Registrant) unasked(cfg *config.Config, mark bool) []waiting {
	if cfg.GetBool(shellconfig.AutoAccept) {
		return nil
	}
	specs, _ := r.configured(cfg)
	allowed, _ := r.allowed(cfg)
	found := r.Folders(cfg)
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.state(cfg.Profile())
	if p.askedRead != p.read {
		p.asked, p.askedFolders, p.askedRead = map[pair]bool{}, map[string]string{}, p.read
	}
	var out []waiting
	for _, spec := range specs {
		if !allowed[spec.pair()] && !p.asked[spec.pair()] {
			out = append(out, waiting{spec: spec, hook: true})
			if mark {
				p.asked[spec.pair()] = true
			}
		}
	}
	for _, f := range found {
		if f.Pending() && p.askedFolders[f.Dir] != f.Folder.Digest {
			out = append(out, waiting{folder: f})
			if mark {
				p.askedFolders[f.Dir] = f.Folder.Digest
			}
		}
	}
	return out
}

// unmark forgets that w was asked about, so the next session that opens asks again.
func (r *Registrant) unmark(cfg *config.Config, w []waiting) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.state(cfg.Profile())
	for _, each := range w {
		if each.hook {
			delete(p.asked, each.spec.pair())
		} else {
			delete(p.askedFolders, each.folder.Dir)
		}
	}
}

// ask raises the approval prompts for what waits for approval in the session opened, one after another, off the caller's goroutine so
// the open is never held up by a person reading a prompt. The prompts end when ctx ends or the registrant closes.
func (r *Registrant) ask(ctx context.Context, cfg *config.Config, opened hooks.SessionOpened) {
	asked := r.unasked(cfg, true)
	if len(asked) == 0 {
		return
	}
	r.asking.Add(1)
	go func() {
		defer r.asking.Done()
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		defer context.AfterFunc(r.life, stop)()
		c := approvals.Context{Session: opened.Session, Config: cfg, Source: opened.Platform}
		for i, w := range asked {
			choice, shown := r.approvals.Choose(ctx, c, w.choosing())
			switch {
			case !shown || ctx.Err() != nil:
				r.unmark(cfg, asked[i:])
				return
			case choice == "":
				r.unmark(cfg, asked[i:i+1])
			case choice == approvals.Always || choice == approvals.Once:
				r.grant(cfg, w, choice == approvals.Always)
			}
		}
	}()
}

// grant approves w as the person chose: in the allowlist when lasting is set, else in memory until the server restarts.
func (r *Registrant) grant(cfg *config.Config, w waiting, lasting bool) {
	if !lasting {
		r.mu.Lock()
		p := r.state(cfg.Profile())
		if w.hook {
			p.unsaved[w.spec.pair()] = true
		} else {
			p.held[w.folder.Dir] = w.folder.Folder.Digest
		}
		r.mu.Unlock()
		r.tell(cfg.Profile())
		return
	}
	var err error
	if w.hook {
		_, err = r.record(cfg, w.spec.Event, w.spec.Written, w.spec.Command)
	} else {
		_, err = r.recordFolder(cfg, w.folder)
	}
	if err != nil {
		log.Warn().Err(err).Msgf("The approval a person gave when a session opened could not be recorded for profile %s", cfg.Profile())
	}
}
