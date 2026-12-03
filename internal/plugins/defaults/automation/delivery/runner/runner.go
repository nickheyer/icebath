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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The places results are delivered to that need no chat app, each inside the profile of the run whose result it is: a session's
// transcript, a notice in the app, a file, a comment on a GitHub pull request and a service's webhook
type targets struct {
	registry *runner.Registry
	// Host whose environment of the profile's commands gh is found and run in
	terminal *terminal.Terminal
}

func Register(registry *runner.Registry, host *terminal.Terminal) {
	registry.Register(targets{registry: registry, terminal: host})
}

// None: every place it delivers to takes the result as it is, with no run of its own
func (targets) Sources() []runner.Source {
	return nil
}

func (t targets) host() *runner.Runner { return t.registry.Host() }

func (t targets) Targets(*config.Config) []runner.Target {
	return []runner.Target{
		{Kind: "session", Title: "Session", About: "A note in a session of this profile, read when it is opened and by its next reply",
			Rest: "id of the session", Deliver: t.note, Check: t.session},
		{Kind: "notice", Title: "Notice", About: "A line in the session in front in a terminal on this profile, or a toast", Deliver: t.notice},
		{Kind: "file", Title: "File", About: "Added to the end of a file of this computer", Rest: "path of the file", Deliver: t.file,
			Check: t.checkFile, Keyed: true},
		{Kind: "github", Title: "GitHub", About: "A comment on a GitHub pull request, posted with the profile's GitHub account",
			Rest: "pull request, as owner/repo#number", Deliver: t.github, Check: t.checkPullRequest, FromEvent: true, Keyed: true},
		{Kind: "webhook", Title: "Webhook", About: "Posted as JSON to a service's webhook, such as an incoming webhook of Teams or Slack",
			Rest: "https address of the webhook", Deliver: t.webhook, Check: checkWebhook},
	}
}

// The session of the id, refused when it is no session of the profile of the settings
func (t targets) owned(ctx context.Context, cfg *config.Config, id string) error {
	store, err := t.host().Store(cfg)
	if err != nil {
		return err
	}
	session, err := store.Get(ctx, id)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return runner.Permanent(fmt.Errorf("There is no session %s to deliver to. Pick another place.", id))
	case err != nil:
		return err
	case session.GetProfile() != cfg.Profile():
		return runner.Permanent(fmt.Errorf("The session %s is of another profile, and results go only to sessions of their own.", id))
	}
	return nil
}

// Refusal of a session that is not there or is of another profile
func (t targets) session(cfg *config.Config, rest string) error {
	return t.owned(context.Background(), cfg, strings.TrimSpace(rest))
}

// Note in the session the rest names, the session the run itself ran in when it names none
func (t targets) note(ctx context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	id := cmp.Or(strings.TrimSpace(rest), delivery.Session)
	if id == "" {
		return runner.Permanent(errors.New("No session was named to deliver to."))
	}
	if id == delivery.Session && !delivery.Failure {
		// The run's own session holds its reply already
		return nil
	}
	if err := t.owned(ctx, cfg, id); err != nil {
		return err
	}
	err := t.host().Note(ctx, id, headed(delivery, "**%s**\n\n%s"))
	if errors.Is(err, sessions.ErrNotFound) {
		return runner.Permanent(fmt.Errorf("There is no session %s to deliver to.", id))
	}
	return err
}

// Notice to the windows of the run's profile alone
func (t targets) notice(_ context.Context, cfg *config.Config, _ string, delivery runner.Delivery) error {
	t.host().Tell(cfg, headed(runner.Delivery{Title: delivery.Title, Failure: delivery.Failure, Bare: delivery.Bare,
		Text: strs.Clip(strs.Line(delivery.Text), 300)}, "%s: %s"))
	return nil
}

// Path of the file an address names: a full path as it is, any other inside the profile's folder
func path(cfg *config.Config, rest string) string {
	path := fsx.ExpandHome(strings.TrimSpace(rest))
	if !filepath.IsAbs(path) {
		path = filepath.Join(cfg.ProfileDir(cfg.Profile()), path)
	}
	return filepath.Clean(path)
}

// Refusal of a file address with no path, or of a path the tools may not write
func (t targets) checkFile(cfg *config.Config, rest string) error {
	if strings.TrimSpace(rest) == "" {
		return errors.New("file needs the path of a file after it, such as file:~/digest.md.")
	}
	if refusal := t.host().Unwritable(cfg, path(cfg, rest)); refusal != "" {
		return errors.New(strs.Full(refusal))
	}
	return nil
}

// Mark of a result in what its delivery adds to a place, a line no reader shows, by which a try of a result that went already finds it
// there; empty for a delivery of no id
func mark(delivery runner.Delivery) string {
	if delivery.ID == "" {
		return ""
	}
	return "<!-- icebath delivery " + delivery.ID + " -->"
}

// Whether the file holds the line, false for one that does not read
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

// Adds the result to the end of the file, under a heading with the time and the mark of the result, unless the tools may not write the
// file; a result whose mark the file holds already went there, and is not added twice
func (t targets) file(_ context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
	target := path(cfg, rest)
	if refusal := t.host().Unwritable(cfg, target); refusal != "" {
		return runner.Permanent(errors.New(strs.Full(refusal)))
	}
	marked := mark(delivery)
	if marked != "" && holds(target, marked) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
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
	if marked != "" {
		heading += "\n" + marked
	}
	_, err = fmt.Fprintf(f, "## %s\n\n%s\n\n", heading, strings.TrimSpace(delivery.Text))
	return errors.Join(err, f.Close())
}

// The text of the delivery under its heading in the form given, which takes the heading then the text; the text alone for a bare result
func headed(delivery runner.Delivery, form string) string {
	text := strings.TrimSpace(delivery.Text)
	if heading := delivery.Heading(); heading != "" {
		return fmt.Sprintf(form, heading, text)
	}
	return text
}
