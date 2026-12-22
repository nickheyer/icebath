package vault

import (
	"context"
	"sync"
	"time"
)

// fillClose bounds how long closing a password manager's fill window may take once the fill is over.
const fillClose = 30 * time.Second

// fillWindow is the fill window a Login holds open, shared by every copy of that Login.
type fillWindow struct {
	mu sync.Mutex
	// Fill calls running inside the window, the last of which to return closes it.
	users int
	// Local store records read when the window opened, nil for a password manager's window.
	records []record
	// Closes a password manager's window, nil for the local store.
	end func(ctx context.Context) error
}

// Filler is an optional Manager ability: Fill opens the manager's fill window for one fill (a lock, a frozen listing or a session), so
// the items, passwords and codes read until the window closes come from one snapshot. It returns the function that closes the window,
// or a nil end when this manager holds no window.
type Filler interface {
	Fill(ctx context.Context, session string) (end func(ctx context.Context) error, err error)
}

// Fill runs work inside the source's fill window, so the item re-read, the secret read and the page write see one snapshot. The local
// store freezes its decrypted records for the window, and a password manager that is a Filler holds a window of its own. held reports
// whether a window is open; a manager without one runs work directly. A Fill call made while the window is open runs inside it. An error
// Fill returns itself, rather than one work returned, means the window failed to open or close.
func (l Login) Fill(ctx context.Context, work func(ctx context.Context, held bool) error) (err error) {
	held, err := l.openFill(ctx)
	if err != nil {
		return err
	}
	if !held {
		return work(ctx, false)
	}
	defer func() {
		if cerr := l.closeFill(ctx); cerr != nil && err == nil {
			err = cerr
		}
	}()
	return work(ctx, true)
}

// openFill opens l's fill window, or joins the one already open, and reports whether a window is held.
func (l Login) openFill(ctx context.Context) (bool, error) {
	w := l.window
	if w == nil {
		return false, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.users > 0 {
		w.users++
		return true, nil
	}
	if l.manager == nil {
		records, err := l.vault.Store(l.cfg).snapshot()
		if err != nil {
			return false, err
		}
		w.records, w.users = records, 1
		return true, nil
	}
	f, ok := l.manager.(Filler)
	if !ok {
		return false, nil
	}
	session, err := l.session()
	if err != nil {
		return false, err
	}
	end, err := f.Fill(ctx, session)
	if err != nil {
		return false, l.failed(err)
	}
	if end == nil {
		return false, nil
	}
	w.end, w.users = end, 1
	return true, nil
}

// closeFill leaves l's fill window and closes it once no other Fill call is inside: the frozen records are cleared, and a password
// manager's window is closed even after ctx ended, so a cancelled fill never leaves the manager locked.
func (l Login) closeFill(ctx context.Context) error {
	w := l.window
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.users--; w.users > 0 {
		return nil
	}
	for _, rec := range w.records {
		clear(rec.Secret)
	}
	end := w.end
	w.records, w.end = nil, nil
	if end == nil {
		return nil
	}
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), fillClose)
	defer cancel()
	if err := end(closing); err != nil {
		return l.failed(err)
	}
	return nil
}

// frozen runs read over the records an open local fill window froze, under the window's lock, and reports whether such a window is open.
func (l Login) frozen(read func(records []record)) bool {
	w := l.window
	if l.manager != nil || w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.users == 0 {
		return false
	}
	read(w.records)
	return true
}

// localItems returns the local store's items, from the open fill window's frozen records when one is held.
func (l Login) localItems() (items []Item, err error) {
	if l.frozen(func(records []record) { items = itemsOf(records) }) {
		return items, nil
	}
	return l.vault.Store(l.cfg).Items()
}

// localSecret returns the secret fields of a local item, from the open fill window's frozen records when one is held.
func (l Login) localSecret(handle string) (secret map[string]string, err error) {
	if l.frozen(func(records []record) { secret, err = secretOf(records, handle) }) {
		return secret, err
	}
	return l.vault.Store(l.cfg).Secret(handle)
}
