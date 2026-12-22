package vault

import (
	"sync"
	"time"
)

// Idle timeout before cached password manager unlock tokens expire.
const idle = 30 * time.Minute

// tokenKey identifies a cached unlock token by profile and backend name.
type tokenKey struct{ profile, backend string }

type token struct {
	value string
	used  time.Time
	// Session ID that unlocked this token, or empty if unlocked through VaultService.Unlock.
	owner string
}

// tokens caches password manager session tokens with idle expiry and lock generation guards.
type tokens struct {
	mu          sync.Mutex
	held        map[tokenKey]*token
	generations map[tokenKey]int
	timer       *time.Timer
}

func newTokens() *tokens {
	return &tokens{held: map[tokenKey]*token{}, generations: map[tokenKey]int{}}
}

// live returns a non-expired token for key, optionally refreshing its last-used timestamp.
func (t *tokens) live(key tokenKey, touch bool) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	held := t.held[key]
	if held == nil {
		return "", false
	}
	if time.Since(held.used) > idle {
		delete(t.held, key)
		return "", false
	}
	if touch {
		held.used = time.Now()
	}
	return held.value, true
}

// begin returns the current lock generation for key.
func (t *tokens) begin(key tokenKey) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.generations[key]
}

// commit stores a token if key was not locked since begin.
func (t *tokens) commit(key tokenKey, value string, generation int, owner string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if generation != t.generations[key] {
		return false
	}
	t.held[key] = &token{value: value, used: time.Now(), owner: owner}
	t.arm()
	return true
}

// forget clears the token for key and increments its generation.
func (t *tokens) forget(key tokenKey) {
	delete(t.held, key)
	t.generations[key]++
}

// lock clears tokens for the named backend in profile, or all backends if backend is empty.
func (t *tokens) lock(profile, backend string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	keys := map[tokenKey]bool{}
	for key := range t.held {
		keys[key] = true
	}
	for key := range t.generations {
		keys[key] = true
	}
	if backend != "" {
		keys[tokenKey{profile, backend}] = true
	}
	for key := range keys {
		if key.profile == profile && (backend == "" || key.backend == backend) {
			t.forget(key)
		}
	}
}

// release clears all tokens unlocked by session.
func (t *tokens) release(session string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, held := range t.held {
		if held.owner == session {
			t.forget(key)
		}
	}
}

// close clears all cached tokens and stops the expiry timer.
func (t *tokens) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.held {
		t.forget(key)
	}
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
}

// arm schedules timer to evict the next expiring token.
func (t *tokens) arm() {
	if t.timer != nil || len(t.held) == 0 {
		return
	}
	var earliest time.Time
	for _, held := range t.held {
		if earliest.IsZero() || held.used.Before(earliest) {
			earliest = held.used
		}
	}
	t.timer = time.AfterFunc(max(time.Until(earliest.Add(idle)), 0)+10*time.Millisecond, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.timer = nil
		for key, held := range t.held {
			if time.Since(held.used) > idle {
				delete(t.held, key)
			}
		}
		t.arm()
	})
}
