package runner

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// targets registers built-in profile-scoped delivery targets: session, notice, file, GitHub, and webhook.
type targets struct {
	registry *runner.Registry
	// terminal provides the profile environment for running external tools such as gh.
	terminal *terminal.Terminal
}

func Register(registry *runner.Registry, host *terminal.Terminal) {
	registry.Register(targets{registry: registry, terminal: host})
}

// Sources returns nil because built-in delivery targets do not originate runs.
func (targets) Sources() []runner.Source {
	return nil
}

func (t targets) host() *runner.Runner { return t.registry.Host() }

func (t targets) Targets(*config.Config) []runner.Target {
	return []runner.Target{
		{Kind: "session", Title: "Session", About: "Note in a profile session, read when opened and on the next reply",
			Rest: "session id", Deliver: t.note, Check: t.session},
		{Kind: "notice", Title: "Notice", About: "A one-time notice to the clients on this profile", Deliver: t.notice},
		{Kind: "file", Title: "File", About: "Appended to a file on the server's computer", Rest: "file path", Deliver: t.file,
			Check: t.checkFile, Keyed: true},
		{Kind: "github", Title: "GitHub", About: "Comment on a GitHub pull request using the profile's account",
			Rest: "pull request, as owner/repo#number", Deliver: t.github, Check: t.checkPullRequest, FromEvent: true, Keyed: true},
		{Kind: "webhook", Title: "Webhook", About: "Posted as JSON to an incoming webhook (such as Slack or Teams)",
			Rest: "https webhook address", Deliver: t.webhook, Check: checkWebhook},
	}
}

// tipOf resolves id to its active continuation tip, returning id unchanged when no continuation exists or id is missing.
func tipOf(ctx context.Context, store sessions.Store, id string) (string, error) {
	tip, err := store.Tip(ctx, id)
	if err != nil {
		if errors.Is(err, sessions.ErrNotFound) {
			return id, nil
		}
		return "", err
	}
	return cmp.Or(tip, id), nil
}

// owned verifies that session id (or its continuation tip) exists and belongs to cfg's profile, returning the resolved tip ID.
func (t targets) owned(ctx context.Context, cfg *config.Config, id string) (string, error) {
	store, err := t.host().Store(cfg)
	if err != nil {
		return "", err
	}
	id, err = tipOf(ctx, store, id)
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, id)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return "", runner.Permanent(fmt.Errorf("Session %q not found for delivery. Choose another target.", id))
	case err != nil:
		return "", err
	case session.GetProfile() != cfg.Profile():
		return "", runner.Permanent(fmt.Errorf("Session %q belongs to another profile; results can only be delivered within the same profile.", id))
	}
	return id, nil
}

// session validates a session delivery target synchronously.
func (t targets) session(cfg *config.Config, rest string) error {
	_, err := t.owned(context.Background(), cfg, strings.TrimSpace(rest))
	return err
}

// note delivers a message to the target session's active continuation tip (or the run's own session when rest is empty).
func (t targets) note(ctx context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	target := strings.TrimSpace(rest)
	id := cmp.Or(target, delivery.Session)
	if id == "" {
		return runner.Permanent(errors.New("No target session specified for delivery."))
	}
	if !delivery.Failure && (target == "" || target == delivery.Session) {
		// Skip non-failure deliveries back to the run's own session, which already has the reply.
		return nil
	}
	if !delivery.Failure && delivery.Session != "" {
		store, err := t.host().Store(cfg)
		if err != nil {
			return err
		}
		own, err := tipOf(ctx, store, delivery.Session)
		if err != nil {
			return err
		}
		resolvedTarget, err := tipOf(ctx, store, id)
		if err != nil {
			return err
		}
		if resolvedTarget == own {
			return nil
		}
	}
	resolved, err := t.owned(ctx, cfg, id)
	if err != nil {
		return err
	}
	err = t.host().Note(ctx, resolved, headed(delivery, "**%s**\n\n%s"))
	if errors.Is(err, sessions.ErrNotFound) {
		return runner.Permanent(fmt.Errorf("Session %q not found for delivery.", resolved))
	}
	return err
}

// notice queues a one-line notice of the delivery for the clients on cfg's profile.
func (t targets) notice(_ context.Context, cfg *config.Config, _ string, delivery runner.Delivery) error {
	t.host().Tell(cfg, headed(runner.Delivery{Title: delivery.Title, Failure: delivery.Failure, Bare: delivery.Bare,
		Text: strs.Line(delivery.Text)}, "%s: %s"))
	return nil
}

// path resolves a file delivery target relative to the profile directory if not absolute.
func path(cfg *config.Config, rest string) string {
	path := fsx.ExpandHome(strings.TrimSpace(rest))
	if !filepath.IsAbs(path) {
		path = filepath.Join(cfg.ProfileDir(cfg.Profile()), path)
	}
	return filepath.Clean(path)
}

// checkFile validates a file delivery target path and write permissions.
func (t targets) checkFile(cfg *config.Config, rest string) error {
	if strings.TrimSpace(rest) == "" {
		return errors.New("file target requires a path, such as file:~/digest.md.")
	}
	if refusal := t.host().Unprompted(cfg, path(cfg, rest)); refusal != "" {
		return errors.New(strs.Full(refusal))
	}
	return nil
}

// mark returns an HTML comment marker for deduplicating retried deliveries, or empty if ID is unset.
func mark(delivery runner.Delivery) string {
	if delivery.ID == "" {
		return ""
	}
	return "<!-- icebath delivery " + delivery.ID + " -->"
}

// holds reports whether the file at path contains an exact trimmed line.
func holds(path, line string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == line {
			return true
		}
	}
	return false
}

// file appends the delivery text under a timestamped heading, skipping duplicates if the delivery marker already exists. The marker
// follows the text, so a delivery whose process died partway through appending it has no marker and its retry appends it again, and a
// line that delivery left cut is closed off first, so the retry's heading starts a line of its own.
func (t targets) file(_ context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	target := path(cfg, rest)
	if refusal := t.host().Unprompted(cfg, target); refusal != "" {
		return runner.Permanent(errors.New(strs.Full(refusal)))
	}
	marked := mark(delivery)
	if marked != "" && holds(target, marked) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	f, err := fsx.OpenRecords(target, 0o600, '\n')
	if err != nil {
		return err
	}
	when := time.Now()
	if zone, _ := cfg.Zone(); zone != nil {
		when = when.In(zone)
	}
	heading := when.Format("2006-01-02 15:04")
	if what := delivery.Heading(); what != "" {
		heading = what + ", " + heading
	}
	text := strings.TrimSpace(delivery.Text)
	if marked != "" {
		text += "\n" + marked
	}
	_, err = fmt.Fprintf(f, "## %s\n\n%s\n\n", heading, text)
	return errors.Join(err, f.Close())
}

// headed formats delivery text with its heading using form when a heading is present.
func headed(delivery runner.Delivery, form string) string {
	text := strings.TrimSpace(delivery.Text)
	if heading := delivery.Heading(); heading != "" {
		return fmt.Sprintf(form, heading, text)
	}
	return text
}
