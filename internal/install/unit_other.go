//go:build !linux && !darwin && !windows

package install

import (
	"context"
	"os/exec"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

func serviceCommand(ctx context.Context, argv ...string) *exec.Cmd {
	return proc.Helper(ctx, nil, argv...)
}

// units finds no service where icebath knows no service manager.
func units(context.Context, string) ([]Unit, error) {
	return nil, nil
}

func backend() (string, string) {
	return "", "icebath knows no service manager on this system, so it cannot install a service here. Start the program icebath from " +
		"the system's own startup scripts."
}

func enroll(context.Context, string, string, shape) (Unit, []string, error) {
	_, why := backend()
	return Unit{}, nil, refused(ServiceUnsupported, why)
}

func (u Unit) start(context.Context) error {
	return refused(ServiceUnsupported, "This system has no service manager icebath can start a service with.")
}

func (u Unit) stop(context.Context) error {
	return refused(ServiceUnsupported, "This system has no service manager icebath can stop a service with.")
}

func (u Unit) restart(context.Context) error {
	return refused(ServiceUnsupported, "This system has no service manager icebath can restart a service with.")
}

func (u Unit) remove(context.Context) ([]string, error) {
	return nil, refused(ServiceUnsupported, "This system has no service manager icebath can remove a service from.")
}

func (u Unit) output(context.Context) string {
	return ""
}

func (u Unit) rewritable() bool {
	return false
}

// remembered has nothing to say where icebath knows no service manager.
func remembered(string) []string {
	return nil
}

// advice has nothing to say where icebath knows no service manager.
func advice(Unit) []string {
	return nil
}

// awaken has nothing to bring up where icebath knows no service manager.
func awaken(context.Context) string {
	return ""
}
