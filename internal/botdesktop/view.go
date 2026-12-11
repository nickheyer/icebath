package botdesktop

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// rfbRelay splices its stdin and stdout onto the sandbox screen's RFB socket, so a viewer reaches an Xvnc whose socket is not on this
// filesystem. python3 ships in every sandbox image and socat does not.
const rfbRelay = `import os,socket,sys,threading
s=socket.socket(socket.AF_UNIX);s.connect(sys.argv[1])
def up():
  while True:
    d=os.read(0,65536)
    if not d: break
    s.sendall(d)
  s.shutdown(socket.SHUT_WR)
threading.Thread(target=up,daemon=True).start()
while True:
  d=s.recv(65536)
  if not d: break
  os.write(1,d)
`

// Viewer timing: how stale the cached input decision may get before the lease file is read again, and how often an attached viewer
// stamps activity so the idle stop never takes a screen someone is watching.
const (
	leaseRefresh  = 250 * time.Millisecond
	activityStamp = time.Minute
)

// ErrNotRunning reports that the screen a viewer asked for is not running or cannot be reached.
var ErrNotRunning = errors.New("The agent desktop is not running. Start it first.")

// GateError reports viewer bytes the input gate refused to frame; the viewer is disconnected with a protocol close.
type GateError struct{ err error }

func (e *GateError) Error() string { return e.err.Error() }
func (e *GateError) Unwrap() error { return e.err }

// relay adapts a sandbox exec stream whose stdin and stdout carry the screen's RFB bytes.
type relay struct{ stream *terminal.Stream }

func (r relay) Read(p []byte) (int, error)  { return r.stream.Stdout.Read(p) }
func (r relay) Write(p []byte) (int, error) { return r.stream.Stdin.Write(p) }

// Close ends the exec client only; Xvnc inside the sandbox stays up. A client that already exited is not an error.
func (r relay) Close() error {
	r.stream.Stdin.Close()
	err := r.stream.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		err = nil
	}
	r.stream.Wait(5 * time.Second)
	r.stream.Stdout.Close()
	return err
}

// OpenRFB connects to cfg's running screen: the host screen's private Unix socket, or an exec relay into the sandbox that hosts it.
func (d *Desktop) OpenRFB(ctx context.Context, cfg *config.Config) (io.ReadWriteCloser, error) {
	inSandbox, err := d.sandboxRunning(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if !inSandbox {
		sock := Socket(cfg)
		if sock == "" {
			return nil, ErrNotRunning
		}
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "unix", sock)
		if err != nil {
			return nil, ErrNotRunning
		}
		return conn, nil
	}
	var stream io.ReadWriteCloser
	err = d.owned(ctx, cfg, func(env terminal.Environment) error {
		if env == nil {
			return ErrNotRunning
		}
		user, err := d.user(env)
		if err != nil {
			return err
		}
		opened, err := terminal.OpenStream(env, []string{"python3", "-c", rfbRelay, remoteDir(env, cfg.Profile()) + "/rfb.sock"}, nil, user, nil)
		if err != nil {
			return err
		}
		stream = relay{opened}
		return nil
	})
	return stream, err
}

// Viewer is one person attached to a screen. Screen bytes arrive through Read, and the viewer's bytes pass through Write and the input
// gate, which forwards keyboard, pointer, clipboard and resize messages only while this viewer holds the control lease.
type Viewer struct {
	d      *Desktop
	cfg    *config.Config
	id     string
	conn   io.ReadWriteCloser
	filter *RFBFilter
	// Closed when another human takes control this viewer held during the connection.
	evicted  chan struct{}
	unlisten func()

	mu sync.Mutex
	// Cached input decision and when it was last refreshed.
	allowed bool
	checked time.Time
	// Whether this viewer held control during the connection since its last hand-back.
	ever    bool
	gone    bool
	stamped time.Time
	once    sync.Once
}

// Attach opens cfg's screen for the viewer named id and subscribes it to lease changes.
func (d *Desktop) Attach(ctx context.Context, cfg *config.Config, id string) (*Viewer, error) {
	conn, err := d.OpenRFB(ctx, cfg)
	if err != nil {
		return nil, err
	}
	holds := d.Lease(cfg).Controls(id)
	v := &Viewer{d: d, cfg: cfg, id: id, conn: conn, evicted: make(chan struct{}), allowed: holds, checked: time.Now(), ever: holds}
	v.filter = NewRFBFilter(v.may)
	v.unlisten = d.Listen(cfg, v.heard)
	d.Touch(cfg)
	return v, nil
}

// may reports whether the viewer's input reaches the screen, reading the lease file again once the cached decision is stale so another
// process's takeover lands within leaseRefresh even when no change event arrives. The file is read outside the lock, and a change event
// heard while it was read wins over the read.
func (v *Viewer) may() bool {
	v.mu.Lock()
	allowed, checked := v.allowed, v.checked
	v.mu.Unlock()
	if time.Since(checked) <= leaseRefresh {
		return allowed
	}
	asked := time.Now()
	controls := readLease(leasePath(v.cfg)).Controls(v.id)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.checked.Equal(checked) {
		v.allowed, v.checked = controls, asked
	}
	return v.allowed
}

// heard applies a lease change: it refreshes the input decision and evicts a viewer whose control another human took. A hand-back to
// the agent forgets that this viewer held control, so a later takeover by someone else leaves it watching.
func (v *Viewer) heard(of *config.Config, event Event) {
	if event.Kind != Leased || of.Profile() != v.cfg.Profile() {
		return
	}
	l := event.Lease
	v.mu.Lock()
	v.allowed, v.checked = l.Controls(v.id), time.Now()
	evict := false
	switch {
	case l.Holder != Human:
		v.ever = false
	case l.Controls(v.id):
		v.ever = true
	default:
		evict = v.ever
	}
	v.mu.Unlock()
	if evict {
		v.once.Do(func() { close(v.evicted) })
	}
}

// Read returns the screen's next bytes. An attached viewer counts as use, so it stamps activity at most once per activityStamp.
func (v *Viewer) Read(p []byte) (int, error) {
	n, err := v.conn.Read(p)
	if n > 0 {
		v.mu.Lock()
		stamp := time.Since(v.stamped) >= activityStamp
		if stamp {
			v.stamped = time.Now()
		}
		v.mu.Unlock()
		if stamp {
			v.d.Touch(v.cfg)
		}
	}
	return n, err
}

// Write passes the viewer's bytes through the input gate and forwards what it allows. A *GateError means the viewer must be
// disconnected with a protocol close; any other error means the screen went away.
func (v *Viewer) Write(p []byte) (int, error) {
	allowed, err := v.filter.Feed(p)
	if len(allowed) > 0 {
		if _, werr := v.conn.Write(allowed); werr != nil {
			return 0, werr
		}
	}
	if err != nil {
		return 0, &GateError{err}
	}
	return len(p), nil
}

// Evicted is closed when another human takes control that this viewer held during the connection.
func (v *Viewer) Evicted() <-chan struct{} { return v.evicted }

// Close detaches the viewer. clean means the viewer closed its window on purpose, which hands control back when it holds it; a
// dropped link keeps the human's control, because they may be mid-login on that screen and reconnect into the same lease.
func (v *Viewer) Close(clean bool) error {
	v.mu.Lock()
	if v.gone {
		v.mu.Unlock()
		return nil
	}
	v.gone = true
	v.mu.Unlock()
	v.unlisten()
	err := v.conn.Close()
	if clean {
		if v.d.Lease(v.cfg).Controls(v.id) {
			if _, rerr := v.d.Release(v.cfg, Handback{Viewer: v.id}); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
	}
	return err
}
