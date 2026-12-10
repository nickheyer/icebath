//go:build linux

package sessions

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// reapTestChild starts a child process that keeps the files open until the test ends, and returns it. The files are passed to it as
// descriptors, so the child has them open from the moment it starts
func reapTestChild(t *testing.T, files ...*os.File) *exec.Cmd {
	t.Helper()
	child := exec.Command("sleep", "600")
	child.ExtraFiles = files
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		child.Process.Kill()
		child.Wait()
	})
	return child
}

// reapTestFile opens the file at path, made when it is missing, and closes it when the test ends
func reapTestFile(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

// The reap reads a process's parent and age from its stat file, and its start time tells it from a later process given the same pid: a
// child that ended is no longer the process read, and a start time other than the one read never names it
func TestReapTargetReadsTheStatFile(t *testing.T) {
	t.Parallel()
	self, ok := reapTargetOf(os.Getpid())
	if !ok {
		t.Fatal("the stat file of this process can't be read")
	}
	if self.parent != os.Getppid() || self.age < 0 || !self.same() {
		t.Fatalf("this process reads as %+v, with the parent %d", self, os.Getppid())
	}
	if (reapTarget{pid: self.pid, start: self.start + 1}).same() {
		t.Fatal("a start time other than this process's names this process")
	}
	child := reapTestChild(t)
	read, ok := reapTargetOf(child.Process.Pid)
	if !ok {
		t.Fatal("the stat file of the child can't be read")
	}
	if read.parent != os.Getpid() || read.age < 0 || read.age > self.age+time.Second || !read.same() {
		t.Fatalf("the child reads as %+v, and this process as %+v", read, self)
	}
	child.Process.Kill()
	child.Wait()
	if read.same() {
		t.Fatal("a child that ended still reads as the process the reap read")
	}
	if _, ok := reapTargetOf(child.Process.Pid); ok {
		t.Fatal("a child that ended reads as a process to reap")
	}
	if alive := awaitGone([]reapTarget{read}, reapGrace); len(alive) != 0 {
		t.Fatalf("the wait for an ended child returned %+v", alive)
	}
}

// The socket states of a process name each TCP socket by its state, the way psutil names them, and each UDP socket as NONE, so a process
// a client uses is never an idle orphan
func TestSocketStatesNameTheConnections(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dialed, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer dialed.Close()
	accepted, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	datagrams, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer datagrams.Close()
	states, ok := socketStates(os.Getpid())
	if !ok {
		t.Fatal("the sockets of this process can't be read")
	}
	for _, want := range []string{"LISTEN", "ESTABLISHED", "NONE"} {
		if !slices.Contains(states, want) {
			t.Errorf("the socket states %v lack %s", states, want)
		}
	}
	if sqlitex.IdleOrphan(1, time.Hour, time.Minute, true, states) {
		t.Fatal("a process with an established connection reads as an idle orphan")
	}
	child := reapTestChild(t)
	child.Process.Kill()
	child.Wait()
	if _, ok := socketStates(child.Process.Pid); ok {
		t.Fatal("the sockets of a process that ended read as known")
	}
}

// Only the live record of a server that another icebath started, that serves no window and whose starter has ended makes a process the
// server the reap may end
func TestOrphanServerReadsTheRecord(t *testing.T) {
	t.Parallel()
	st, _ := quietStore(t)
	self := st.self()
	if self == "" {
		t.Fatal("the test store has no process key")
	}
	orphaned := running.Process{PID: 4242, Purpose: running.AsServer, Spawner: "ended"}
	windowed := orphaned
	windowed.Windows = []running.Window{{ID: "w1", Profile: "default"}}
	for _, c := range []struct {
		name   string
		record running.Process
		want   bool
	}{
		{"a server whose starter ended", orphaned, true},
		{"a window", running.Process{PID: 4242, Purpose: running.AsWindow, Spawner: "ended"}, false},
		{"a server that serves a window", windowed, false},
		{"a server nobody started", running.Process{PID: 4242, Purpose: running.AsServer}, false},
		{"a server whose starter runs", running.Process{PID: 4242, Purpose: running.AsServer, Spawner: self}, false},
	} {
		if got := st.orphanServer([]running.Process{c.record}, 4242); got != c.want {
			t.Errorf("%s reads as an orphaned server %v, want %v", c.name, got, c.want)
		}
	}
	if st.orphanServer([]running.Process{orphaned}, 4343) {
		t.Error("a process without a record reads as an orphaned server")
	}
}

// The candidates of the reap are the processes the scan proves hold the database, also through a folder reached by a link, each once.
// A holder whose parent runs is never ended, and stays running
func TestReapKeepsAHolderWithALiveParent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	actual := filepath.Join(dir, "actual")
	if err := os.Mkdir(actual, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(dir, "linked")
	if err := os.Symlink(actual, linked); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(linked, "held.db")
	child := reapTestChild(t, reapTestFile(t, path), reapTestFile(t, path+"-wal"))
	holders := foreignHolders(path)
	candidates := reapCandidates(path, append(holders, holder{pid: child.Process.Pid, target: "the files of a process can't be read",
		unsure: true}))
	if !slices.Equal(candidates, []int{child.Process.Pid}) {
		t.Fatalf("the reap candidates are %v from the holders %+v, want the child %d alone", candidates, holders, child.Process.Pid)
	}
	st, _ := quietStore(t)
	if reaped := st.reapOrphans(path, holders, 0); len(reaped) != 0 {
		t.Fatalf("the reap ended %v, whose parent runs", reaped)
	}
	if target, ok := reapTargetOf(child.Process.Pid); !ok || !target.same() {
		t.Fatal("the child holding the database no longer runs after the reap")
	}
}
