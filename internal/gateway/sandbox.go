package gateway

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes of a file read out of a sandbox to be sent to a chat
const sandboxLimit = 50 << 20

// A path in quotes a reply can name it in, whatever it holds
func quoted(path string) string {
	for _, mark := range []string{`"`, "'", "`"} {
		if !strings.Contains(path, mark) {
			return mark + path + mark
		}
	}
	return `"` + path + `"`
}

// Has the files a reply names for the chat be files of this computer, where the commands of the profile run in a sandbox, whose paths
// are no paths here. A file of the profile's caches is named by where it is kept here, one of the folder the sandbox shares with this
// computer by its place in that folder, and any other is read out of the sandbox of the session into the media cache. One that can't
// be had is taken out of the reply, with a line saying why. Where commands run on this computer the reply is left as it is
func (g *Gateway) fetched(ctx context.Context, cfg *config.Config, session, markdown string) string {
	if g.terminal == nil || !strings.Contains(markdown, "MEDIA:") || !g.terminal.Sandboxed(cfg) {
		return markdown
	}
	sandbox, release := g.leased(ctx, cfg, session)
	defer release()
	var problems []string
	text := MediaTags(markdown, func(tag, named, cut string) string {
		if lower := strings.ToLower(named); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			return tag
		}
		// A bare path may run into the punctuation of its sentence, which is dropped where the file is not named so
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
	text = strings.TrimSpace(blank.ReplaceAllString(text, "\n\n"))
	if len(problems) > 0 {
		text = strings.TrimSpace(text + "\n\n" + strings.Join(problems, "\n"))
	}
	return text
}

// The sandbox the session runs its commands in, when it has one now: taken up the first time held is called, which gives it each time
// after, nil for none and for no session, and let go of by release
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

// The file of this computer that holds what a path of the sandbox names, read out of the sandbox where it is nowhere here, never with
// strict sending on; else why it can't be had
func (g *Gateway) hosted(ctx context.Context, cfg *config.Config, sandbox func() *terminal.Lease, named string) (string, string) {
	host, unsent := g.terminal.Fetched(ctx, cfg, sandbox, named, cfg.GetBool(gatewayconfig.StrictFiles), sandboxLimit)
	if unsent == nil {
		return host, ""
	}
	switch unsent.Kind {
	case terminal.UnsentPartial:
		return "", "a file is named for a chat by its whole path."
	case terminal.UnsentMissing:
		return "", "there is no such file."
	case terminal.UnsentStopped:
		return "", "the sandbox it is in is not running for this chat."
	case terminal.UnsentStrict:
		return "", "strict sending is on, and files are not read out of a sandbox for chats."
	case terminal.UnsentKept:
		return "", "files kept there are not sent to chats."
	}
	if unsent.Reason != "" {
		return "", strs.Full(unsent.Reason)
	}
	return "", "it could not be read out of the sandbox."
}

// What a file kept in the media caches is called when it is sent on: the name its sender gave it for a document, which the cache keeps
// after what it names the file by
func called(file string) string {
	return mediacache.Called(filepath.Base(file))
}
