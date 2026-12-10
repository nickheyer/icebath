//go:build linux || darwin

package sessions

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// The reserve stays free: a count that leaves fdReserve descriptors or fewer below the limit has no room, one that leaves more has room, a
// count past the limit has none, a count the system gives no way to take leaves room, and a count that found no descriptor for itself
// leaves none (upstream test_no_read_connection_is_opened_without_descriptor_headroom with 250 of 256 open, and
// test_fd_headroom_guard_fails_open_where_it_cannot_measure)
func TestDescriptorRoomKeepsTheReserveFree(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		limit uint64
		open  int
		known bool
		room  bool
	}{
		{256, 250, true, false},
		{256, 10, true, true},
		{256, 256 - fdReserve, true, false},
		{256, 256 - fdReserve - 1, true, true},
		{256, 300, true, false},
		{256, -1, true, false},
		{256, 0, false, true},
	} {
		if got := fdSpare(c.limit, c.open, c.known); got != c.room {
			t.Errorf("fdSpare(%d, %d, %t) = %t, want %t", c.limit, c.open, c.known, got, c.room)
		}
	}
}

// The count of the open descriptors follows the files this process opens. Other goroutines of the test process may close a descriptor
// meanwhile, so the count after 32 more files is checked against half of them
func TestDescriptorCountFollowsTheOpenFiles(t *testing.T) {
	before, known := countDescriptors()
	if !known || before < 3 {
		t.Fatalf("the process counted %d open descriptors, known %t", before, known)
	}
	dir := t.TempDir()
	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	for i := range 32 {
		f, err := os.Create(filepath.Join(dir, strconv.Itoa(i)))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if after, _ := countDescriptors(); after < before+16 {
		t.Fatalf("the count went from %d to %d after 32 files opened", before, after)
	}
}

// Close to the limit on open files the readers stop growing: a read that finds every open reader busy waits for one instead of opening
// another, and the read still runs once one is free. When the process has files to spare again, the next read that takes a reader lets
// the pool grow back to readPool, and a new reader opens (upstream test_no_read_connection_is_opened_without_descriptor_headroom)
func TestReadersStopGrowingNearTheLimitOnOpenFiles(t *testing.T) {
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k14-room', '1')`)
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var held []*sql.Conn
	defer func() {
		for _, conn := range held {
			conn.Close()
		}
	}()
	for len(held) == 0 || db.Stats().Idle > 0 {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	open, known := countDescriptors()
	if !known {
		t.Fatal("the process can't count its open descriptors")
	}
	lowered := limit
	lowered.Cur = uint64(open + fdReserve/2)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lowered); err != nil {
		t.Fatal(err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
			t.Fatal(err)
		}
	}
	defer restore()
	if fdRoom() {
		t.Fatalf("the process sees room for readers with %d descriptors open under a limit of %d", open, lowered.Cur)
	}
	waiting, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	extra, err := db.Conn(waiting)
	cancel()
	if err == nil {
		extra.Close()
		t.Fatal("a reader opened while the process was short of descriptors")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a read that found every open reader busy answered %v, want a wait for one", err)
	}
	if stats := db.Stats(); stats.OpenConnections != len(held) || stats.MaxOpenConnections != len(held) {
		t.Fatalf("short of descriptors the pool has %d readers open under a limit of %d, want %d under %d", stats.OpenConnections,
			stats.MaxOpenConnections, len(held), len(held))
	}
	restore()
	if !fdRoom() {
		t.Fatal("the process sees no room for readers under its own limit")
	}
	if err := held[0].Close(); err != nil {
		t.Fatal(err)
	}
	if held[0], err = db.Conn(ctx); err != nil {
		t.Fatal(err)
	}
	if most := db.Stats().MaxOpenConnections; most != readPool {
		t.Fatalf("with files to spare again the pool opens %d readers at most, want %d", most, readPool)
	}
	grown, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	held = append(held, grown)
	if n := db.Stats().OpenConnections; n != len(held) {
		t.Fatalf("the pool has %d readers open after it grew, want %d", n, len(held))
	}
}
