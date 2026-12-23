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

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// reapTestChild starts a child process that keeps files open via passed descriptors until the test ends.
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

// reapTestFile opens or creates path and registers cleanup to close it when the test ends.
func reapTestFile(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

// reapTargetOf reads ppid and start time from /proc/<pid>/stat, and rejects zombie processes and mismatched start times.
func TestReapTargetReadsTheStatFile(t *testing.T) {
	t.Parallel()
	self, ok := reapTargetOf(os.Getpid())
	if !ok {
		t.Fatal("failed to read self stat file")
	}
	if self.parent != os.Getppid() || self.age < 0 || !self.same() {
		t.Fatalf("self stat = %+v, ppid = %d", self, os.Getppid())
	}
	if (reapTarget{pid: self.pid, start: self.start + 1}).same() {
		t.Fatal("mismatched start time matched self process")
	}
	child := reapTestChild(t)
	read, ok := reapTargetOf(child.Process.Pid)
	if !ok {
		t.Fatal("failed to read child stat file")
	}
	if read.parent != os.Getpid() || read.age < 0 || read.age > self.age+time.Second || !read.same() {
		t.Fatalf("child stat = %+v, self = %+v", read, self)
	}
	child.Process.Kill()
	child.Wait()
	if read.same() {
		t.Fatal("exited child still matched reap target")
	}
	if _, ok := reapTargetOf(child.Process.Pid); ok {
		t.Fatal("exited child returned valid reap target")
	}
	if alive := awaitGone([]reapTarget{read}, reapGrace); len(alive) != 0 {
		t.Fatalf("exited child stat returned %+v", alive)
	}
}

// socketStates reports TCP states and UDP NONE entries so active connections prevent idle orphan detection.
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
		t.Fatal("failed to read process socket states")
	}
	for _, want := range []string{"LISTEN", "ESTABLISHED", "NONE"} {
		if !slices.Contains(states, want) {
			t.Errorf("socket states %v missing %s", states, want)
		}
	}
	if sqlitex.IdleOrphan(1, time.Hour, time.Minute, true, states) {
		t.Fatal("process with ESTABLISHED socket marked as idle orphan")
	}
	child := reapTestChild(t)
	child.Process.Kill()
	child.Wait()
	if _, ok := socketStates(child.Process.Pid); ok {
		t.Fatal("exited process reported known socket states")
	}
}

// orphanServer matches only live windowless server records started by an exited parent process.
func TestOrphanServerReadsTheRecord(t *testing.T) {
	t.Parallel()
	st, _ := quietStore(t)
	self := st.self()
	if self == "" {
		t.Fatal("test store has no process key")
	}
	orphaned := running.Process{PID: 4242, Purpose: running.AsServer, Spawner: "ended"}
	windowed := orphaned
	windowed.Windows = []running.Window{{ID: "w1", Profile: "default"}}
	for _, c := range []struct {
		name   string
		record running.Process
		want   bool
	}{
		{"server with exited starter", orphaned, true},
		{"a program with an embedded server", running.Process{PID: 4242, Purpose: running.AsEmbedded, Spawner: "ended"}, false},
		{"a server that serves a window", windowed, false},
		{"a server nobody started", running.Process{PID: 4242, Purpose: running.AsServer}, false},
		{"server with live starter", running.Process{PID: 4242, Purpose: running.AsServer, Spawner: self}, false},
	} {
		if got := st.orphanServer([]running.Process{c.record}, 4242); got != c.want {
			t.Errorf("%s orphanServer = %v, want %v", c.name, got, c.want)
		}
	}
	if st.orphanServer([]running.Process{orphaned}, 4343) {
		t.Error("process without live record matched as orphaned server")
	}
}

// reapCandidates deduplicates PIDs holding the database (including symlinked dirs) while processes with living parents remain alive.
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
		t.Fatalf("reapCandidates = %v from holders %+v, want child %d only", candidates, holders, child.Process.Pid)
	}
	st, _ := quietStore(t)
	if reaped := st.reapOrphans(path, holders, 0); len(reaped) != 0 {
		t.Fatalf("reapOrphans terminated %v with live parent", reaped)
	}
	if target, ok := reapTargetOf(child.Process.Pid); !ok || !target.same() {
		t.Fatal("child process holding database exited unexpectedly after reapOrphans")
	}
}
