package server

import (
	"context"
	"errors"
	"io"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/device/bridge"
	"github.com/nickheyer/icebath/v2/internal/server"
	devicev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/device/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/device/v1/devicev1connect"
)

type service struct {
	bridge  *bridge.Bridge
	windows *server.Windows
}

func Register(registry *server.Registry, windows *server.Windows, b *bridge.Bridge) {
	registry.Register(&service{bridge: b, windows: windows})
}

func (s *service) Mount(services *connect.Server) {
	devicev1connect.RegisterDeviceServiceHandler(services, s)
}

// Offers tells a client this server takes a declared device and serves its requests, so a client offers its computer only to a server
// that can use it.
func (s *service) Offers() server.Offers {
	return server.Offers{Features: []string{DeviceBridge}}
}

// DeviceBridge is the feature a server names in capability negotiation when a window may declare the user's computer.
const DeviceBridge = "device_bridge"

// DeviceDeclared hands every device declaration a window makes to the bridge, with nil once the window is gone.
func (s *service) DeviceDeclared(window string, device *server.Device) {
	s.bridge.Declared(window, device)
}

// Showing tells the bridge a window started or stopped showing a session, which a device-declaring window offers its device.
func (s *service) Showing(window, profile, session string, on bool) {
	s.bridge.Showing(window, profile, session, on)
}

// Acted tells the bridge the user acted in a session from a window, which a device-declaring window offers its device.
func (s *service) Acted(window, profile, session string) {
	s.bridge.Acted(window, profile, session)
}

// Serve carries the requests for the calling window's declared device and the client's answers. Only a window that declared the device
// with execution on may serve it, and only its own requests reach it.
func (s *service) Serve(ctx context.Context, stream devicev1connect.DeviceServiceServeServerStream) error {
	window := server.WindowID(ctx)
	if window == "" {
		return connect.NewError(connect.CodeFailedPrecondition, "Serving the user's computer needs a window. Send the "+
			server.WindowHeader+" header with the window's ID.")
	}
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	open := first.GetOpen()
	if open == nil || open.GetDeviceId() == "" {
		return connect.NewError(connect.CodeInvalidArgument, "The first message must open the stream with the device_id the "+
			"window declared.")
	}
	declared, ok := s.windows.Device(window)
	if !ok || declared.Off() || declared.ID != open.GetDeviceId() {
		return connect.NewError(connect.CodeFailedPrecondition, "This window has not declared device "+open.GetDeviceId()+
			" with execution turned on. Declare it with ServerService.Declare, then serve it.")
	}
	// An open Serve stream keeps the window live, as any stream of it does.
	leave := s.windows.Attend(window, server.Own(ctx))
	defer leave()
	serving := s.bridge.Serve(ctx, window, declared.ID)
	defer s.bridge.Unserve(serving)
	if err := stream.Send(&devicev1.ServeResponse{Kind: &devicev1.ServeResponse_Ready{Ready: &devicev1.Ready{DeviceId: declared.ID}}}); err != nil {
		return err
	}
	received := make(chan error, 1)
	go func() {
		for {
			in, err := stream.Receive()
			if err != nil {
				received <- err
				return
			}
			if answer := in.GetAnswer(); answer != nil {
				serving.Answer(answer)
			}
		}
	}()
	for {
		select {
		case out := <-serving.Out():
			if err := stream.Send(out); err != nil {
				return err
			}
		case <-serving.Done():
			return connect.NewError(connect.CodeAborted, "This stream no longer serves the device: another Serve stream from "+
				"the window took over, or the window closed.")
		case err := <-received:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
