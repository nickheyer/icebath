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

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Frames on the standard input and output of a program icebath started
type stdioLink struct {
	conn *wire.Conn
}

func (l stdioLink) call(ctx context.Context, request *protocolv1.Frame, result proto.Message) error {
	return l.conn.Call(ctx, request, result)
}

func (l stdioLink) notify(notice *protocolv1.Frame) { l.conn.Notify(notice) }

// Serves icebath on the standard input and output until icebath closes them or asks the program to end, then unloads the extension and
// exits. What the extension prints goes to its standard error, which icebath writes to the extension's log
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
		// A second signal ends the program at once
		stop()
	}
	err = errors.Join(err, self.unloading())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
