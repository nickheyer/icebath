package server

import (
	"context"
	"crypto/sha256"
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/server"
	botdesktopv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1"
)

// install is one install DesktopService.Install started: every event it sent so far, which each stream that follows it is sent from
// its first event on, and how it ended.
type install struct {
	// name keys the install among the installs a request ID started, empty for one started without a request ID
	name string

	mu     sync.Mutex
	events []*botdesktopv1.InstallEvent
	over   bool
	// failed is why the install ended without its outcome, nil when it sent one
	failed error
	// moved closes, and is replaced, when an event is added or the install ends
	moved chan struct{}
}

// add records event and wakes the streams that follow the install.
func (i *install) add(event *botdesktopv1.InstallEvent) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.events = append(i.events, event)
	close(i.moved)
	i.moved = make(chan struct{})
}

// close ends the install, with failed as the error of the streams that follow it, or nil once its outcome was added.
func (i *install) close(failed error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.over, i.failed = true, failed
	close(i.moved)
	i.moved = make(chan struct{})
}

// follow sends every event of the install to send, from the first one, and each later one as it comes, until the install ends, when it
// returns why the install failed, or until ctx ends or send fails. A password ask is sent while asking reports that it still waits for
// its answer, so a stream that follows an install later is not asked for a password the install already has.
func (i *install) follow(ctx context.Context, send func(*botdesktopv1.InstallEvent) error, asking func(id string) bool) error {
	next := 0
	for {
		i.mu.Lock()
		pending := i.events[next:]
		over, failed, moved := i.over, i.failed, i.moved
		i.mu.Unlock()
		next += len(pending)
		for _, event := range pending {
			if id := event.GetPassword(); id != "" && !asking(id) {
				continue
			}
			if err := send(event); err != nil {
				return err
			}
		}
		if over {
			return failed
		}
		select {
		case <-ctx.Done():
			return nil
		case <-moved:
		}
	}
}

// begun returns the install the request ID key started for profile, which a stream sent again with it follows, and reports false, or
// returns a new install and reports true. Without a key every install is new and no stream follows it later. The installs keyed are
// the latest server.ReceiptsKept, the oldest forgotten first.
func (s *service) begun(profile, key string) (*install, bool) {
	fresh := &install{moved: make(chan struct{})}
	if key == "" {
		return fresh, true
	}
	// The key is hashed, so an install is kept in the same few bytes however long a request ID a client sends.
	sum := sha256.Sum256([]byte(profile + "\x00" + key))
	fresh.name = string(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if run := s.installs[fresh.name]; run != nil {
		return run, false
	}
	if s.installs == nil {
		s.installs = map[string]*install{}
	}
	s.installs[fresh.name] = fresh
	s.started = append(s.started, fresh.name)
	if over := len(s.started) - server.ReceiptsKept; over > 0 {
		for _, old := range s.started[:over] {
			delete(s.installs, old)
		}
		s.started = slices.Delete(s.started, 0, over)
	}
	return fresh, true
}

// forget drops run from the installs a request ID started, so the same request ID sent again starts an install of its own.
func (s *service) forget(run *install) {
	if run.name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.installs[run.name] == run {
		delete(s.installs, run.name)
		s.started = slices.DeleteFunc(s.started, func(name string) bool { return name == run.name })
	}
}
