package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/kernel"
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
		ctx, stop := signal.NotifyContext(context.Background(), signals...)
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
			os.Exit(code)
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
		os.Exit(1)
	}()
}

func run(ctx context.Context, args []string) error {
	flag, args, err := profilecli.Pick(args, os.Stderr)
	if err != nil {
		return err
	}
	serving := len(args) > 0 && args[0] == "server" && !cli.Helped(args[1:])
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
	if len(args) > 0 && (args[0] == "-z" || args[0] == "--oneshot" || strings.HasPrefix(args[0], "--oneshot=") || strings.HasPrefix(args[0], "-z=")) {
		args = append([]string{"chat"}, args...)
	}
	yolo := config.Yes(os.Getenv("ICEBATH_YOLO_MODE"))
	if i, end := slices.Index(args, "--yolo"), slices.Index(args, "--"); i >= 0 && (end < 0 || i < end) {
		args = slices.Delete(slices.Clone(args), i, i+1)
		yolo = true
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return kernel.Compose(ctx, cancel, config.New(dir)).Start(kernel.RunOptions{
		Args:     args,
		Dir:      dir,
		Serving:  serving,
		Boot:     boot,
		Picked:   picked,
		PickedBy: by,
		Yolo:     yolo,
	})
}
