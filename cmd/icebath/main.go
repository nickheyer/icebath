package main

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
	kernelapp "github.com/nickheyer/icebath/v2/internal/kernel/app"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profilecli "github.com/nickheyer/icebath/v2/internal/profile/cli"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

func main() {
	proc.Main(func() {
		signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
		if !signal.Ignored(syscall.SIGHUP) {
			signals = append(signals, syscall.SIGHUP)
		}
		signaled, stop := signal.NotifyContext(context.Background(), signals...)
		ctx, end := context.WithCancelCause(signaled)
		// Forward a Windows service stop request to the stop context, naming it as the cause the shutdown forensics record.
		go func() {
			select {
			case <-proc.Stopping():
				end(errServiceStop)
			case <-ctx.Done():
			}
		}()
		context.AfterFunc(ctx, func() {
			stop()
			handleSecondSignal(signals)
		})
		if err := run(ctx, os.Args[1:]); err != nil {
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

// errServiceStop is the stop cause when the Windows service manager asks icebath to stop.
var errServiceStop = errors.New("the Windows service manager asked icebath to stop")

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

func run(ctx context.Context, args []string) error {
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
	if len(args) > 0 && (args[0] == "-z" || args[0] == "--oneshot" || strings.HasPrefix(args[0], "--oneshot=") || strings.HasPrefix(args[0], "-z=")) {
		args = append([]string{"chat"}, args...)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx = launch.WithStartup(ctx, startup)
	// Compose the headless kernel and attach the terminal frontend so diagnostics, reports, and CLI commands include its facets.
	prog := kernel.ComposeHeadless(ctx, cancel, config.New(dir))
	return prog.Start(kernel.RunOptions{
		Args:     args,
		Dir:      dir,
		Serving:  serving,
		Boot:     boot,
		Picked:   picked,
		PickedBy: by,
		Yolo:     yolo,
	}, kernelapp.New(prog))
}
