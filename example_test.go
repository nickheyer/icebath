package icebath_test

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// A program runs an icebath server inside its own process and calls it through a client of that server. Dir is left empty, so the
// server serves the settings folder the icebath program uses: the one ICEBATH_HOME names, or the icebath folder in the user config
// folder. A private server keeps to the clients of this program.
func ExampleStart() {
	ctx := context.Background()
	srv, err := icebath.Start(ctx, icebath.ServerOptions{Private: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer srv.Stop()
	c, err := srv.Client(ctx, icebath.ClientOptions{Label: icebath.Label{Name: "notes", Kind: icebath.KindDesktop}, Answers: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer c.Close()
	pong, err := serverv1connect.NewServerServiceClient(c.Conn()).Ping(ctx, &serverv1.PingRequest{})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(pong.GetPong())
	// Output: true
}

// A program on the server's computer attaches to the server of a settings folder through the folder's control channel. Here the server
// is one this program started itself, which publishes the folder to every client of this computer.
func ExampleLocal() {
	ctx := context.Background()
	srv, err := icebath.Start(ctx, icebath.ServerOptions{})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer srv.Stop()
	c, err := icebath.Local(ctx, srv.Dir(), icebath.ClientOptions{Answers: true, DesktopLocal: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer c.Close()
	fmt.Println(c.Reach().Local)
	// Output: true
}

// A program dials a server with its password, as it dials one on another computer. Here the server is one this program runs, listening
// on a loopback port with the password the program gave it.
func ExampleRemote() {
	ctx := context.Background()
	// The password is a setting of the server, which its listener takes when it starts.
	setup, err := icebath.Start(ctx, icebath.ServerOptions{Private: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	own, err := setup.Client(ctx, icebath.ClientOptions{})
	if err == nil {
		_, err = configv1connect.NewConfigServiceClient(own.Conn()).Set(ctx, &configv1.SetRequest{Key: "server.token",
			Value: "example-password-1"})
		own.Close()
	}
	setup.Stop()
	if err != nil {
		fmt.Println(err)
		return
	}
	srv, err := icebath.Start(ctx, icebath.ServerOptions{Dedicated: true, Listen: "127.0.0.1:0"})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer srv.Stop()
	address, err := icebath.Normalize("http://"+srv.Address(), "example-password-1")
	if err != nil {
		fmt.Println(err)
		return
	}
	c, err := icebath.Remote(ctx, address, icebath.ClientOptions{Answers: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer c.Close()
	fmt.Println(icebath.SameComputer(c.Reach().Server), c.Reach().Local)
	// Output: true false
}

// A program follows the icebath program's own rule for which server to use: the profile's saved server, this computer's server of the
// folder, or an embedded server it starts. Here nothing serves the folder, so the client starts an embedded server, which stops at
// Close.
func ExampleConnect() {
	c, err := icebath.Connect(context.Background(), icebath.ConnectOptions{Client: icebath.ClientOptions{Answers: true}})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer c.Close()
	reach := c.Reach()
	fmt.Println(reach.Profile, reach.Server == "", reach.Fell == "")
	// Output: default true true
}
