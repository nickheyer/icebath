package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profilecli "github.com/nickheyer/icebath/v2/internal/profile/cli"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// errServiceStop is the stop cause when the Windows service manager asks icebath to stop.
var errServiceStop = errors.New("the Windows service manager asked icebath to stop")

// errProgramStop is the stop cause when icebath terminates its own run context internally.
var errProgramStop = errors.New("icebath stopped itself")

// Main runs the complete icebath process lifecycle with signal handling, error formatting, and exit codes using front
// (or headless when nil).
func Main(front Frontend) {
	// The program file is identified first, before a Windows service starts, while it is still the file this process runs.
	skills.Pin()
	// Name lookups go to the DNS servers the platform lists before anything connects.
	httpx.ConfigureResolver()
	proc.Main(func() {
		signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
		if !signal.Ignored(syscall.SIGHUP) {
			signals = append(signals, syscall.SIGHUP)
		}
		signaled, stop := signal.NotifyContext(context.Background(), signals...)
		defer stop()
		ctx, end := context.WithCancelCause(signaled)
		defer end(nil)
		// Forward a Windows service stop request to the stop context, naming it as the cause the shutdown forensics record.
		go func() {
			select {
			case <-proc.Stopping():
				end(errServiceStop)
			case <-ctx.Done():
			}
		}()
		stopAfter := context.AfterFunc(ctx, func() {
			stop()
			handleSecondSignal(signals)
		})
		err := Run(ctx, os.Args[1:], front)
		stopAfter()
		if err != nil {
			code := 1
			if status, ok := errors.AsType[interface {
				error
				ExitCode() int
			}](err); ok {
				code = status.ExitCode()
			}
			for _, line := range kernel.FormatErrors(err) {
				fmt.Fprintln(os.Stderr, line)
			}
			proc.Exit(code)
		}
	})
}

func handleSecondSignal(signals []os.Signal) {
	second := make(chan os.Signal, 1)
	signal.Notify(second, signals...)
	go func() {
		got := <-second
		logs.Spill()
		signal.Reset(signals...)
		if self, err := os.FindProcess(os.Getpid()); err == nil && self.Signal(got) == nil {
			time.Sleep(time.Second)
		}
		proc.Exit(1)
	}()
}

// Run parses icebath startup arguments, composes the headless kernel, and runs front (or headless CLI/server mode when front is nil).
func Run(ctx context.Context, args []string, front Frontend) error {
	// A caller that enters here identifies the program file first too.
	skills.Pin()
	// The file watch self-test works in a folder in the temporary folder, which it removes before this process ends.
	defer fsx.EndWatchProof()
	claimed := term.ClaimResumeToken()
	flag, args, err := profilecli.Pick(args, os.Stderr)
	if err != nil {
		return err
	}
	// Extract --yolo before parsing the subcommand so "icebath --yolo server" matches "icebath server --yolo".
	yolo := config.Yes(os.Getenv("ICEBATH_YOLO_MODE"))
	if i, end := slices.Index(args, "--yolo"), slices.Index(args, "--"); i >= 0 && (end < 0 || i < end) {
		args = slices.Delete(slices.Clone(args), i, i+1)
		yolo = true
	}
	serving := len(args) > 0 && args[0] == "server" && !cli.Helped(args[1:])
	// Arm the startup watchdog so the service manager restarts a stalled server.
	startup := launch.NewStartup()
	defer startup.Disarm()
	if serving {
		startup.Arm(0)
	}
	boot, err := profile.Booted(serving || os.Getpid() == 1)
	if err != nil {
		return err
	}
	dir, pinned, err := profile.Home()
	if err != nil {
		return err
	}
	picked, by := profile.Chosen(flag, pinned)
	name := picked
	if name == "" {
		name = profile.Opening(dir)
	}
	if name != "" {
		if sudo := profile.SudoHome(dir, name); sudo != "" {
			dir, picked = sudo, name
		}
	}
	startup.Logs(filepath.Join(dir, "logs"))
	if len(args) > 0 && (args[0] == "-z" || args[0] == "--oneshot" ||
		strings.HasPrefix(args[0], "--oneshot=") || strings.HasPrefix(args[0], "-z=")) {
		args = append([]string{"chat"}, args...)
	}

	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	cancel := func() { end(errProgramStop) }
	ctx = launch.WithStartup(ctx, startup)
	prog := kernel.ComposeHeadless(ctx, cancel, config.New(dir))
	if serving {
		// A server has no terminal, and the standard binary supplies its frontend when the service manager launches it too, so the
		// server runs without one. What only a window's own process can say about its terminal, the doctor checks and the report
		// sections of the frontend, reaches a server from each window attached to it, which answers the server's asks for them.
		front = nil
	}
	return prog.Start(kernel.RunOptions{
		Args:        args,
		Dir:         dir,
		Serving:     serving,
		Boot:        boot,
		Picked:      picked,
		PickedBy:    by,
		Yolo:        yolo,
		ResumeToken: claimed,
	}, adapt(front))
}
