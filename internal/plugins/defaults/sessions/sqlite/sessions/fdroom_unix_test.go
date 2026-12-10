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

// fdSpare enforces fdReserve headroom below limit, fails open on unknown counts, and fails closed on count == -1.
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

// Open file descriptor count tracks newly opened files within tolerance for concurrent background activity.
func TestDescriptorCountFollowsTheOpenFiles(t *testing.T) {
	before, known := countDescriptors()
	if !known || before < 3 {
		t.Fatalf("openDescriptors = %d, known=%t", before, known)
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
		t.Fatalf("descriptor count moved from %d to %d after opening 32 files", before, after)
	}
}

// Reader pool stops opening new connections under low descriptor headroom, queues reads until a reader finishes, and resumes growth once headroom recovers.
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
		t.Fatal("process cannot count open file descriptors")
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
		t.Fatalf("unexpected headroom with %d open descriptors under limit %d", open, lowered.Cur)
	}
	waiting, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	extra, err := db.Conn(waiting)
	cancel()
	if err == nil {
		extra.Close()
		t.Fatal("opened new reader despite low descriptor headroom")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended read = %v, want timeout waiting for reader", err)
	}
	if stats := db.Stats(); stats.OpenConnections != len(held) || stats.MaxOpenConnections != len(held) {
		t.Fatalf("pool open connections = %d (max %d), want %d (max %d)", stats.OpenConnections,
			stats.MaxOpenConnections, len(held), len(held))
	}
	restore()
	if !fdRoom() {
		t.Fatal("unexpected lack of descriptor headroom under restored limit")
	}
	if err := held[0].Close(); err != nil {
		t.Fatal(err)
	}
	if held[0], err = db.Conn(ctx); err != nil {
		t.Fatal(err)
	}
	if most := db.Stats().MaxOpenConnections; most != readPool {
		t.Fatalf("recovered pool opened %d readers max, want %d", most, readPool)
	}
	grown, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	held = append(held, grown)
	if n := db.Stats().OpenConnections; n != len(held) {
		t.Fatalf("pool opened %d connections after growth, want %d", n, len(held))
	}
}
