//go:build !wasip1

package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

type stdioLink struct {
	conn *wire.Conn
}

func (l stdioLink) call(ctx context.Context, request *protocolv1.Frame, result proto.Message) error {
	return l.conn.Call(ctx, request, result)
}

func (l stdioLink) notify(notice *protocolv1.Frame) { l.conn.Notify(notice) }

// builtinLink returns nil because a process extension links to icebath over stdio only once Main runs.
func builtinLink() link {
	return nil
}

// Main connects to icebath over stdin/stdout and serves requests until disconnected or signaled.
// Stdout is redirected to stderr so extension output is captured in logs.
func Main() {
	out := os.Stdout
	os.Stdout = os.Stderr
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	conn := wire.NewConn(os.Stdin, out, self.serve)
	self.mu.Lock()
	self.link = stdioLink{conn: conn}
	self.mu.Unlock()
	ended := make(chan error, 1)
	go func() { ended <- conn.Run(ctx) }()
	var err error
	select {
	case err = <-ended:
	case <-ctx.Done():
		// Exit immediately on a second signal.
		stop()
	}
	err = errors.Join(err, self.unloading())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
