package client

import (
	"context"
	"sync"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
)

// InProcess returns a client of the services of a server inside this process, found on the first call so the client can exist before
// the server mounts them. Its requests carry id's headers and arrive with no peer address, so the server counts them as its own
// process's and every standing guard passes. A nil id sends no window headers.
func InProcess(services func() *connect.Server, id *Identity) *connect.Client {
	return connected(&inProcess{services: services}, id, nil)
}

// inProcess opens the in-process transport on first use, once the server has mounted its services.
type inProcess struct {
	services  func() *connect.Server
	once      sync.Once
	transport connect.Transport
}

func (t *inProcess) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	t.once.Do(func() { t.transport = connectinprocess.New(t.services()) })
	return t.transport.NewClientStream(ctx, spec)
}
