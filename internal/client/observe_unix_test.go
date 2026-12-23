//go:build unix

package client

import (
	"bufio"
	"context"
	"encoding/json"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// channel answers the control channel for the settings folder dir in place of a server, until the returned function or the test's
// end closes it: each connection sends one request line and gets the line reply returns for it, or no answer at all while reply
// returns nil. The socket is private to this account, like the socket a server makes.
func channel(t *testing.T, dir string, reply func(server.ControlRequest) []byte) func() {
	t.Helper()
	path := filepath.Join(dir, server.ControlSocket)
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		t.Fatal(err)
	}
	quit := make(chan struct{})
	var answering sync.WaitGroup
	stop := sync.OnceFunc(func() {
		close(quit)
		listener.Close()
		answering.Wait()
	})
	t.Cleanup(stop)
	answering.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			answering.Go(func() {
				defer conn.Close()
				line, err := bufio.NewReader(conn).ReadBytes('\n')
				if err != nil {
					return
				}
				var request server.ControlRequest
				if json.Unmarshal(line, &request) != nil {
					return
				}
				answer := reply(request)
				if answer == nil {
					<-quit
					return
				}
				conn.Write(append(answer, '\n'))
			})
		}
	})
	return stop
}

// answered is the line a server answers a control request with when it gives result.
func answered(t *testing.T, result any) []byte {
	t.Helper()
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	line, err := json.Marshal(server.ControlResponse{OK: true, Protocol: server.ControlProtocol, Result: encoded})
	if err != nil {
		t.Fatal(err)
	}
	return line
}

// identifies answers every control request with identity.
func identifies(t *testing.T, identity server.Identity) func(server.ControlRequest) []byte {
	t.Helper()
	line := answered(t, identity)
	return func(server.ControlRequest) []byte { return line }
}

// readyAt is the identity a ready server answers for the settings folder dir when it runs this build and listens at address.
func readyAt(dir, address string) server.Identity {
	build := install.Running()
	return server.Identity{Protocol: server.ControlProtocol, Instance: "instance-a", PID: os.Getpid(), State: server.StateReady,
		Version: build.Version, Commit: build.Commit, Folder: server.Folder(dir), Address: address, Since: time.Now(),
		Profiles: []string{"default"}}
}

// socketAt makes a socket at path with mode for the rest of the test.
func socketAt(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// shortFolder makes a folder with a short path for the rest of the test, so a fallback socket fits inside it as it does where the
// server binds one.
func shortFolder(t *testing.T) string {
	t.Helper()
	folder, err := os.MkdirTemp("/tmp", "ib")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(folder) })
	return folder
}

func TestTheAnswerOfTheControlChannelDecidesTheState(t *testing.T) {
	for _, c := range []struct {
		name          string
		change        func(*server.Identity)
		state, reason string
		// said is text the observation's Why must contain, empty when the case expects Why to stay nil
		said string
	}{
		{"a ready server", func(*server.Identity) {}, StateReady, "", ""},
		{"a ready server on every interface", func(i *server.Identity) { i.Address = "0.0.0.0:7781" }, StateReady, "", ""},
		{"a ready server on the IPv6 loopback", func(i *server.Identity) { i.Address = "[::1]:7781" }, StateReady, "", ""},
		{"a starting server", func(i *server.Identity) { i.State = server.StateStarting }, StateStarting, "", ""},
		{"a starting server with no address yet", func(i *server.Identity) { i.State, i.Address = server.StateStarting, "" },
			StateStarting, "", ""},
		{"a draining server", func(i *server.Identity) { i.State = server.StateDraining }, StateDraining, "", ""},
		{"a program hosting the folder", func(i *server.Identity) { i.Embedded = true }, StateHosted, "",
			"with an embedded icebath server"},
		{"a program hosting the folder on every interface", func(i *server.Identity) { i.Embedded, i.Address = true, "0.0.0.0:7781" },
			StateHosted, "", "0.0.0.0:7781"},
		{"a program that stops hosting", func(i *server.Identity) { i.Embedded, i.State = true, server.StateDraining }, StateDraining,
			"", ""},
		{"an older control protocol", func(i *server.Identity) { i.Protocol = server.ControlProtocol - 1 }, StateIncompatible,
			ReasonProtocol, "control protocol"},
		{"a newer control protocol", func(i *server.Identity) { i.Protocol = server.ControlProtocol + 1 }, StateIncompatible,
			ReasonProtocol, "control protocol"},
		{"a server for another folder", func(i *server.Identity) { i.Folder = "0123456789abcdef" }, StateConflict, ReasonFolder,
			"another folder"},
		{"a server with no instance", func(i *server.Identity) { i.Instance = "" }, StateInaccessible, ReasonIdentity, "cannot be trusted"},
		{"a server with no process", func(i *server.Identity) { i.PID = 0 }, StateInaccessible, ReasonIdentity, "cannot be trusted"},
		{"an unknown supervisor", func(i *server.Identity) { i.Supervisor = "upstart" }, StateInaccessible, ReasonSupervisor,
			`"upstart"`},
		{"an unknown state", func(i *server.Identity) { i.State = "paused" }, StateInaccessible, ReasonState, `"paused"`},
		{"an address on another computer", func(i *server.Identity) { i.Address = "192.0.2.1:7781" }, StateInaccessible, ReasonAddress,
			`"192.0.2.1:7781"`},
		{"an address with no port", func(i *server.Identity) { i.Address = "127.0.0.1" }, StateInaccessible, ReasonAddress, ""},
		{"a ready server with no address", func(i *server.Identity) { i.Address = "" }, StateInaccessible, ReasonAddress, ""},
		{"a program hosting the folder on another computer", func(i *server.Identity) { i.Embedded, i.Address = true, "192.0.2.1:7781" },
			StateInaccessible, ReasonAddress, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := lone(t)
			sent := readyAt(dir, "127.0.0.1:7781")
			c.change(&sent)
			channel(t, dir, identifies(t, sent))
			seen := Observe(limited(t), dir)
			if seen.State != c.state || seen.Reason != c.reason {
				t.Fatalf("Observe = %q, %q (%v), want %q, %q", seen.State, seen.Reason, seen.Why, c.state, c.reason)
			}
			if seen.Identity.Instance != sent.Instance || seen.Identity.Address != sent.Address || seen.Identity.Embedded != sent.Embedded {
				t.Errorf("Observe kept the identity %+v, want %+v", seen.Identity, sent)
			}
			switch {
			case c.said == "" && c.reason == "" && c.state != StateHosted && seen.Why != nil:
				t.Errorf("Why = %v, want nothing", seen.Why)
			case c.said != "" && (seen.Why == nil || !strings.Contains(seen.Why.Error(), c.said)):
				t.Errorf("Why = %v, want it to say %q", seen.Why, c.said)
			case c.reason != "" && seen.Why == nil:
				t.Errorf("Why is nil, but the reason %q needs a sentence", c.reason)
			}
		})
	}
}

func TestEverySupervisorAServerMayNameIsKnown(t *testing.T) {
	for _, kind := range supervisors {
		dir := lone(t)
		sent := readyAt(dir, "127.0.0.1:7781")
		sent.Supervisor = kind
		stop := channel(t, dir, identifies(t, sent))
		if seen := Observe(limited(t), dir); seen.State != StateReady {
			t.Errorf("Observe with the supervisor %q = %q, %q, want ready", kind, seen.State, seen.Reason)
		}
		stop()
	}
}

func TestAPeerThatIsNoServerIsAConflict(t *testing.T) {
	for _, c := range []struct {
		name  string
		reply string
	}{
		{"a peer that does not speak JSON", "hello"},
		{"a peer that refuses to identify", `{"ok":false,"protocol":1,"error":"No.","code":"unknown_verb"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := lone(t)
			channel(t, dir, func(server.ControlRequest) []byte { return []byte(c.reply) })
			seen := Observe(limited(t), dir)
			if seen.State != StateConflict || seen.Reason != ReasonPeer || seen.Why == nil ||
				!strings.Contains(seen.Why.Error(), "Something other than an icebath server") {
				t.Fatalf("Observe = %+v, want a conflict with a foreign peer", seen)
			}
			if action, err := Next(seen); err != nil || action != ActRejectConflict {
				t.Fatalf("Next(conflict) = %q, %v, want %q", action, err, ActRejectConflict)
			}
		})
	}
}

func TestASilentChannelIsAServerStarting(t *testing.T) {
	dir := lone(t)
	channel(t, dir, func(server.ControlRequest) []byte { return nil })
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	seen := Observe(ctx, dir)
	if seen.State != StateStarting || seen.Reason != ReasonControlTimeout || seen.Why == nil {
		t.Fatalf("Observe with a channel that does not answer = %+v, want starting, %q", seen, ReasonControlTimeout)
	}
}

func TestALookThatEndedBeforeTheChannelAnsweredIsNoConflict(t *testing.T) {
	dir := lone(t)
	channel(t, dir, identifies(t, readyAt(dir, "127.0.0.1:7781")))
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	seen := Observe(ended, dir)
	if seen.State == StateConflict {
		t.Fatalf("Observe with a look that ended = %+v, a conflict although the channel never answered", seen)
	}
	if seen.State != StateStarting || seen.Reason != ReasonControlTimeout || seen.Why == nil ||
		!strings.Contains(seen.Why.Error(), "ended before it answered") {
		t.Fatalf("Observe with a look that ended = %+v, want starting, %q, with a sentence that says the look ended", seen,
			ReasonControlTimeout)
	}
	if action, err := Next(seen); err != nil || action != ActWaitOwner {
		t.Fatalf("Next(a look that ended) = %q, %v, want %q", action, err, ActWaitOwner)
	}
}

func TestAnAnsweringChannelIsTrustedOnlyWhenItIsPrivate(t *testing.T) {
	t.Run("an open socket", func(t *testing.T) {
		dir := lone(t)
		channel(t, dir, identifies(t, readyAt(dir, "127.0.0.1:7781")))
		socket := filepath.Join(dir, server.ControlSocket)
		if err := os.Chmod(socket, 0o666); err != nil {
			t.Fatal(err)
		}
		seen := Observe(t.Context(), dir)
		if seen.State != StateInaccessible || seen.Reason != reasonMode || seen.Why == nil ||
			!strings.Contains(seen.Why.Error(), "Run chmod 600 "+quote(socket)+".") {
			t.Fatalf("Observe with an open socket = %+v, want inaccessible with its repair", seen)
		}
	})
	t.Run("a folder other accounts write", func(t *testing.T) {
		dir := lone(t)
		channel(t, dir, identifies(t, readyAt(dir, "127.0.0.1:7781")))
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
		seen := Observe(t.Context(), dir)
		if seen.State != StateInaccessible || seen.Reason != reasonMode || seen.Why == nil ||
			!strings.Contains(seen.Why.Error(), "Run chmod go-w ") {
			t.Fatalf("Observe in a folder others write = %+v, want inaccessible with its repair", seen)
		}
	})
}

func TestTheControlChannelIsCheckedNodeByNode(t *testing.T) {
	// fallback returns the fallback socket path the server binds for dir, under a new private folder.
	fallback := func(t *testing.T, dir string) string {
		return filepath.Join(shortFolder(t), server.FallbackPrefix+server.Folder(dir), server.FallbackSocket)
	}
	// point writes the pointer of dir naming target, with mode.
	point := func(t *testing.T, dir, target string, mode fs.FileMode) string {
		pointer := filepath.Join(dir, server.ControlPointer)
		if err := os.WriteFile(pointer, []byte(target+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(pointer, mode); err != nil {
			t.Fatal(err)
		}
		return pointer
	}
	// made makes the fallback folder of target with mode.
	made := func(t *testing.T, target string, mode fs.FileMode) {
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(target), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		// set lays out the control channel for dir and returns the path to the faulty node, or empty when nothing is wrong
		set    func(t *testing.T, dir string) string
		reason string
		fix    string
	}{
		{"an empty folder", func(*testing.T, string) string { return "" }, "", ""},
		{"a private socket", func(t *testing.T, dir string) string {
			socketAt(t, filepath.Join(dir, server.ControlSocket), 0o600)
			return ""
		}, "", ""},
		{"an open socket", func(t *testing.T, dir string) string {
			socket := filepath.Join(dir, server.ControlSocket)
			socketAt(t, socket, 0o666)
			return socket
		}, reasonMode, "Run chmod 600 "},
		{"a file in place of the socket", func(t *testing.T, dir string) string {
			socket := filepath.Join(dir, server.ControlSocket)
			if err := os.WriteFile(socket, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return socket
		}, reasonPath, "Move it away"},
		{"a folder other accounts write", func(t *testing.T, dir string) string {
			if err := os.Chmod(dir, 0o777); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(dir, 0o700) })
			return dir
		}, reasonMode, "Run chmod go-w "},
		{"an open socket a private pointer replaces", func(t *testing.T, dir string) string {
			socketAt(t, filepath.Join(dir, server.ControlSocket), 0o666)
			target := fallback(t, dir)
			made(t, target, 0o700)
			socketAt(t, target, 0o600)
			point(t, dir, target, 0o600)
			return ""
		}, "", ""},
		{"a private pointer to a private socket", func(t *testing.T, dir string) string {
			target := fallback(t, dir)
			made(t, target, 0o700)
			socketAt(t, target, 0o600)
			point(t, dir, target, 0o600)
			return ""
		}, "", ""},
		{"an open pointer", func(t *testing.T, dir string) string {
			return point(t, dir, fallback(t, dir), 0o644)
		}, reasonMode, "Run chmod 600 "},
		{"a pointer that is a link", func(t *testing.T, dir string) string {
			pointer := filepath.Join(dir, server.ControlPointer)
			if err := os.Symlink(fallback(t, dir), pointer); err != nil {
				t.Fatal(err)
			}
			return pointer
		}, reasonPath, "Move it away"},
		{"a pointer to a relative path", func(t *testing.T, dir string) string {
			return point(t, dir, server.FallbackSocket, 0o600)
		}, reasonPointer, "Remove it"},
		{"a pointer to another folder's socket", func(t *testing.T, dir string) string {
			return point(t, dir, filepath.Join(shortFolder(t), server.FallbackPrefix+"0123456789abcdef", server.FallbackSocket), 0o600)
		}, reasonPointer, "Remove it"},
		{"a pointer to a socket with another name", func(t *testing.T, dir string) string {
			return point(t, dir, filepath.Join(filepath.Dir(fallback(t, dir)), "other.sock"), 0o600)
		}, reasonPointer, "Remove it"},
		{"a pointer too large to point to a socket", func(t *testing.T, dir string) string {
			return point(t, dir, "/"+strings.Repeat("a", pointerLongest), 0o600)
		}, reasonPointer, "Remove it"},
		{"a pointer to a socket that is not there yet", func(t *testing.T, dir string) string {
			point(t, dir, fallback(t, dir), 0o600)
			return ""
		}, "", ""},
		{"an open socket and a pointer to a socket that is not there yet", func(t *testing.T, dir string) string {
			socket := filepath.Join(dir, server.ControlSocket)
			socketAt(t, socket, 0o666)
			point(t, dir, fallback(t, dir), 0o600)
			return socket
		}, reasonMode, "Run chmod 600 "},
		{"a pointer to a socket in an open folder", func(t *testing.T, dir string) string {
			target := fallback(t, dir)
			made(t, target, 0o755)
			socketAt(t, target, 0o600)
			point(t, dir, target, 0o600)
			return filepath.Dir(target)
		}, reasonMode, "Run chmod 700 "},
		{"a pointer to an open socket", func(t *testing.T, dir string) string {
			target := fallback(t, dir)
			made(t, target, 0o700)
			socketAt(t, target, 0o666)
			point(t, dir, target, 0o600)
			return target
		}, reasonMode, "Run chmod 600 "},
		{"a pointer to a file in place of a socket", func(t *testing.T, dir string) string {
			target := fallback(t, dir)
			made(t, target, 0o700)
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			point(t, dir, target, 0o600)
			return target
		}, reasonPath, "Move it away"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := lone(t)
			fault := c.set(t, dir)
			found := inspect(dir)
			if c.reason == "" {
				if found != nil {
					t.Fatalf("inspect = %v, want nothing wrong", found)
				}
				return
			}
			if found == nil || found.Reason != c.reason || !strings.Contains(found.Detail, fault) || !strings.Contains(found.Fix, c.fix) {
				t.Fatalf("inspect = %+v, want %q about %s with a fix saying %q", found, c.reason, fault, c.fix)
			}
		})
	}
	t.Run("a file in place of the folder", func(t *testing.T) {
		file := filepath.Join(lone(t), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if found := inspect(file); found == nil || found.Reason != reasonPath {
			t.Fatalf("inspect(file) = %+v, want %q", found, reasonPath)
		}
	})
	t.Run("a folder that is not there", func(t *testing.T) {
		if found := inspect(filepath.Join(lone(t), "missing")); found != nil {
			t.Fatalf("inspect(missing folder) = %v, want nothing to check", found)
		}
	})
}

func TestAPathIsQuotedAsOneWordOfAShellCommand(t *testing.T) {
	for path, want := range map[string]string{
		"/tmp/plain":       "/tmp/plain",
		"/tmp/with space":  "'/tmp/with space'",
		"/tmp/it's":        `'/tmp/it'\''s'`,
		"/tmp/$HOME":       "'/tmp/$HOME'",
		"/tmp/~user/x":     "'/tmp/~user/x'",
		"/tmp/semi;colon":  "'/tmp/semi;colon'",
		"/tmp/star*glob?x": "'/tmp/star*glob?x'",
	} {
		if got := quote(path); got != want {
			t.Errorf("quote(%q) = %q, want %q", path, got, want)
		}
	}
}
