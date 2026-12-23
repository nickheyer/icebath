package tools

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	visionconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/vision/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// embedSide is the long-edge pixel cap for native embeds: the image rides every later request, so a screenshot is kept near this size.
const embedSide = 1568

// seen identifies one image loaded natively in one session.
type seen struct {
	session, image string
}

// loads counts native image loads per session and image, evicting the oldest pair past remembered entries.
type loads struct {
	mu     sync.Mutex
	counts map[seen]*list.Element
	// order holds *load values from oldest to newest insertion.
	order list.List
}

// load is one counted (session, image) pair.
type load struct {
	key   seen
	count int
}

// reserve counts one load of key in session and returns a refusal when limit (greater than zero) loads were already counted. The
// check and the count happen under one lock, so a parallel batch on the same image cannot pass a check taken before any of it counted.
func (l *loads) reserve(session, key string, limit int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := seen{session, key}
	if at, ok := l.counts[id]; ok {
		counted := at.Value.(*load)
		if limit > 0 && counted.count >= limit {
			return failure(fmt.Sprintf("vision_analyze refused: this image has already been loaded into context %s in this session (region crops from the same "+
				"file count too), and every native load re-sends the full image on each later API call. Answer from what you can already see, or ask the user. "+
				"(limit %d)", strs.Count(counted.count, "time"), limit))
		}
		counted.count++
		return ""
	}
	if l.counts == nil {
		l.counts = map[seen]*list.Element{}
	}
	l.counts[id] = l.order.PushBack(&load{key: id, count: 1})
	for len(l.counts) > remembered {
		oldest := l.order.Front()
		delete(l.counts, oldest.Value.(*load).key)
		l.order.Remove(oldest)
	}
	return ""
}

// release gives back one load reserved for key in session when the embed did not happen, forgetting the pair at zero.
func (l *loads) release(session, key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := seen{session, key}
	at, ok := l.counts[id]
	if !ok {
		return
	}
	if counted := at.Value.(*load); counted.count > 1 {
		counted.count--
		return
	}
	delete(l.counts, id)
	l.order.Remove(at)
}

// looks returns the per-image load limit for the session (0 means unlimited). Subagents run unattended and cannot be steered mid-loop,
// so they take the subagent limit; an explicit session limit binds them too when it is stricter.
func looks(env *tools.Env) int {
	limit := max(env.Config.GetInt(visionconfig.MaxCallsPerImage), 0)
	if env.Delegated == nil {
		return limit
	}
	child := max(env.Config.GetInt(visionconfig.SubagentLooks), 0)
	switch {
	case child == 0:
		return limit
	case limit == 0:
		return child
	}
	return min(child, limit)
}

// handles match the lines surfaces write into a user message for each image it carries natively: the attachment handles subagent tasks
// and board workers write, and the line chat platforms write for an image the user sent. They are compiled on first use.
var handles = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		regexp.MustCompile(`(?m)^\[Image attached(?: at)?: (.+?)\]\s*$`),
		regexp.MustCompile(`\[The user sent an image, kept at (.+?)\]`),
	}
})

// riding lists the images that ride the active user message natively, by source identity and by content digest.
type riding struct {
	keys    map[string]bool
	digests map[[sha256.Size]byte]bool
}

// attached reads the images the active user message carries natively. Handles count only when the message carries image parts, since a
// handle without pixels means the image was not embedded.
func attached(ctx context.Context, call *tools.Call) riding {
	message := hooks.MessageOf(ctx)
	if message == nil {
		return riding{}
	}
	var r riding
	for _, media := range message.GetMedia() {
		if !strings.HasPrefix(media.GetMimeType(), "image/") {
			continue
		}
		if r.digests == nil {
			r.digests = map[[sha256.Size]byte]bool{}
		}
		r.digests[sha256.Sum256(media.GetData())] = true
	}
	if r.digests == nil {
		return r
	}
	text := message.GetText()
	for _, pattern := range handles() {
		for _, match := range pattern.FindAllStringSubmatch(text, -1) {
			if source := strings.TrimSpace(match[1]); source != "" {
				if r.keys == nil {
					r.keys = map[string]bool{}
				}
				r.keys[imageKey(call, source)] = true
			}
		}
	}
	return r
}

// already is the tool result for an image that already rides the active user message: a native re-embed would put the same pixels into
// the same request twice, while a region crop still embeds because it returns new detail.
func already() string {
	out, _ := json.Marshal(struct {
		Success bool   `json:"success"`
		Already bool   `json:"already_in_context"`
		Message string `json:"message"`
	}{true, true, "This image is already attached natively to the current user message, so you can see it now. Answer with your built-in " +
		"vision, or pass a region to zoom into part of it."})
	return string(out)
}
