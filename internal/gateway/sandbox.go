package gateway

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/mediacache"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sandboxLimit is the maximum file size in bytes copied out of a sandbox for chat delivery.
const sandboxLimit = 50 << 20

// quoted wraps path in quotes or backticks so MEDIA: tags preserve spaces.
func quoted(path string) string {
	for _, mark := range []string{`"`, "'", "`"} {
		if !strings.Contains(path, mark) {
			return mark + path + mark
		}
	}
	return `"` + path + `"`
}

// fetched resolves MEDIA: paths in markdown from a sandboxed session to host paths
// (profile cache, shared workspace folder, or copied out of the sandbox).
func (g *Gateway) fetched(ctx context.Context, cfg *config.Config, session, markdown string) string {
	text, unsent := g.fetchedApart(ctx, cfg, session, markdown)
	return withUnsent(text, unsent)
}

// fetchedApart is fetched returning the files the sandbox could not hand over apart from the text, as sentences naming each and saying
// why, so a post from outside the chat reports them to its caller.
func (g *Gateway) fetchedApart(ctx context.Context, cfg *config.Config, session, markdown string) (string, []string) {
	if g.terminal == nil || !strings.Contains(markdown, "MEDIA:") || !g.terminal.Sandboxed(cfg) {
		return markdown, nil
	}
	// Mangled paths of files a registrant made on the host are mended first, so they are not looked for in the sandbox.
	markdown = g.mend(cfg, markdown)
	sandbox, release := g.leased(ctx, cfg, session)
	defer release()
	var problems []string
	text := MediaTags(markdown, func(tag, named, cut string) string {
		if lower := strings.ToLower(named); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			return tag
		}
		// Try the trimmed path if an unquoted path absorbed trailing sentence punctuation.
		candidates := []string{named}
		if cut != named {
			candidates = append(candidates, cut)
		}
		problem := ""
		for _, candidate := range candidates {
			host, why := g.hosted(ctx, cfg, sandbox, candidate)
			if host != "" {
				return "MEDIA:" + quoted(host)
			}
			if problem == "" {
				problem = why
			}
		}
		problems = append(problems, fmt.Sprintf("%s was not sent: %s", named, problem))
		return ""
	})
	return strings.TrimSpace(blank().ReplaceAllString(text, "\n\n")), problems
}

// leased returns the session's current command sandbox. held leases the sandbox on its first call and returns it on later calls, or nil
// when there is no sandbox or session. release frees the sandbox.
func (g *Gateway) leased(ctx context.Context, cfg *config.Config, session string) (held func() *terminal.Lease, release func()) {
	if g.terminal == nil {
		return func() *terminal.Lease { return nil }, func() {}
	}
	return g.terminal.Leased(cfg, session, func() (string, error) {
		store, err := g.store(cfg)
		if err != nil {
			return "", err
		}
		kept, err := store.Get(ctx, session)
		if err != nil {
			return "", err
		}
		return kept.GetDirectory(), nil
	})
}

// hosted resolves a single sandbox path to a host path or returns an error reason.
func (g *Gateway) hosted(ctx context.Context, cfg *config.Config, sandbox func() *terminal.Lease, named string) (string, string) {
	host, unsent := g.terminal.Fetched(ctx, cfg, sandbox, named, cfg.GetBool(gatewayconfig.StrictFiles), sandboxLimit)
	if unsent == nil {
		return host, ""
	}
	switch unsent.Kind {
	case terminal.UnsentPartial:
		return "", "files sent to a chat need an absolute path."
	case terminal.UnsentMissing:
		return "", "there is no such file."
	case terminal.UnsentStopped:
		return "", "the sandbox it is in is not running for this chat."
	case terminal.UnsentStrict:
		return "", "strict sending is enabled, so files are not copied out of a sandbox."
	case terminal.UnsentKept:
		return "", "files kept there are not sent to chats."
	}
	if unsent.Reason != "" {
		return "", strs.Full(unsent.Reason)
	}
	return "", "the file could not be copied out of the sandbox."
}

// called extracts the original document filename encoded in a media cache path.
func called(file string) string {
	return mediacache.Called(filepath.Base(file))
}
