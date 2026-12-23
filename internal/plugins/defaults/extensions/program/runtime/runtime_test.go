package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

var (
	helperDir string
	helperBin string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "icebath-runtime-helper-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create helper temp dir: %v\n", err)
		os.Exit(1)
	}
	bin := "helper"
	if goruntime.GOOS == "windows" {
		bin += ".exe"
	}
	goExe := "go"
	if found, err := exec.LookPath("go"); err == nil {
		goExe = found
	} else if root := goruntime.GOROOT(); root != "" {
		goExe = filepath.Join(root, "bin", "go")
	}
	build := exec.Command(goExe, "build", "-o", filepath.Join(dir, bin), "./testdata/helper")
	if out, err := build.CombinedOutput(); err != nil {
		os.RemoveAll(dir)
		fmt.Fprintf(os.Stderr, "build testdata helper: %v\n%s\n", err, string(out))
		os.Exit(1)
	}
	helperDir, helperBin = dir, bin
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func withDrain(t *testing.T, d time.Duration) {
	t.Helper()
	prev := drain
	drain = d
	t.Cleanup(func() { drain = prev })
}

// TestStdoutFrameReceivedBeforeDone verifies a protocol frame written right before process exit stays readable even when the reader starts late.
func TestStdoutFrameReceivedBeforeDone(t *testing.T) {
	withDrain(t, 2*time.Second)
	rt := program{registry: &extensions.Registry{}}

	for i := range 20 {
		proc, err := rt.Start(t.Context(), extensions.Spec{
			Dir:   helperDir,
			Entry: []string{helperBin, "frame"},
			Env:   os.Environ(),
		})
		if err != nil {
			t.Fatalf("run %d: Start() err = %v", i, err)
		}

		// Start the reader after the short-lived process has already written its frame and exited.
		time.Sleep(25 * time.Millisecond)

		select {
		case <-proc.Done():
			t.Fatalf("run %d: Done closed before stdout was read", i)
		default:
		}

		var mu sync.Mutex
		var got []string
		conn := wire.NewConn(proc, proc, func(_ context.Context, frame *protocolv1.Frame) (proto.Message, error) {
			if logMsg := frame.GetLog(); logMsg != nil {
				mu.Lock()
				got = append(got, logMsg.GetMessage())
				mu.Unlock()
			}
			return nil, nil
		})
		if err := conn.Run(t.Context()); err != nil {
			t.Fatalf("run %d: conn.Run() err = %v", i, err)
		}

		mu.Lock()
		msgs := append([]string(nil), got...)
		mu.Unlock()
		if len(msgs) != 1 || msgs[0] != "last-frame" {
			t.Fatalf("run %d: received messages = %v, want [last-frame]", i, msgs)
		}

		select {
		case <-proc.Done():
		case <-time.After(drain / 2):
			t.Fatalf("run %d: Done did not close promptly after EOF", i)
		}
		if err := proc.Err(); err != nil {
			t.Fatalf("run %d: proc.Err() = %v, want nil", i, err)
		}
	}
}

// TestDoneClosesWhenStdoutUnread verifies Done closes after drain when the process exits and nobody reads stdout.
func TestDoneClosesWhenStdoutUnread(t *testing.T) {
	withDrain(t, 150*time.Millisecond)
	rt := program{registry: &extensions.Registry{}}

	start := time.Now()
	proc, err := rt.Start(t.Context(), extensions.Spec{
		Dir:   helperDir,
		Entry: []string{helperBin, "frame"},
		Env:   os.Environ(),
	})
	if err != nil {
		t.Fatalf("Start() err = %v", err)
	}

	select {
	case <-proc.Done():
		elapsed := time.Since(start)
		if elapsed < drain/2 {
			t.Fatalf("Done closed after %v, want at least ~%v (drain)", elapsed, drain)
		}
	case <-time.After(10 * drain):
		t.Fatalf("Done did not close within %v when stdout was unread", 10*drain)
	}
}

type blockingLogWriter struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (w *blockingLogWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(p), nil
}

// TestDoneClosesWhenLogWriterBlocks verifies a stuck stderr log writer cannot prevent Done from closing within 2*drain.
func TestDoneClosesWhenLogWriterBlocks(t *testing.T) {
	withDrain(t, 150*time.Millisecond)
	rt := program{registry: &extensions.Registry{}}

	logs := &blockingLogWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(logs.release) })

	proc, err := rt.Start(t.Context(), extensions.Spec{
		Dir:   helperDir,
		Entry: []string{helperBin, "stderr"},
		Env:   os.Environ(),
		Log:   logs,
	})
	if err != nil {
		t.Fatalf("Start() err = %v", err)
	}
	go io.Copy(io.Discard, proc)

	select {
	case <-logs.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stderr log write to block")
	}

	// wait() runs at most two drain timers (initial drain wait plus post-close copier wait) after the child exits.
	limit := 2*drain + 500*time.Millisecond
	select {
	case <-proc.Done():
	case <-time.After(limit):
		t.Fatalf("Done did not close within %v while stderr log writer was blocked", limit)
	}
}
