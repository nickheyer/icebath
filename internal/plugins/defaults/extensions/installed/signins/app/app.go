package app

import (
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	signinsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/signins/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/signins/v1/signinsv1connect"
)

// Time limit for the providers screen to learn the extensions' sign-ins when it opens
const listWait = 3 * time.Second

// Connect ways that extension sign-ins add to the providers screen
type connectors struct{}

func Register(ways *providerapp.Registry) {
	ways.Register(connectors{})
}

// Connectors returns a connector for each kind of provider where an extension from the window's profile brings a sign-in. Each sign-in
// runs on its own page. The result is empty while the server can't list the sign-ins
func (connectors) Connectors(conn *connect.Client) []providerapp.Connector {
	client := signinsv1connect.NewSignInServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), listWait)
	defer cancel()
	listed, err := client.Methods(ctx, &signinsv1.MethodsRequest{})
	if err != nil {
		return nil
	}
	ways := map[string][]credentials.SignIn{}
	for _, method := range listed.GetMethods() {
		for _, kind := range method.GetProviders() {
			ways[kind] = append(ways[kind], credentials.SignIn{Spec: kind, Title: cmp.Or(method.GetTitle(), method.GetName()),
				Type: credentials.OAuth, Run: run(client, method, kind)})
		}
	}
	var out []providerapp.Connector
	for _, kind := range slices.Sorted(maps.Keys(ways)) {
		out = append(out, providerapp.SignIns(conn, kind, ways[kind]...))
	}
	return out
}

// Runs the sign-in in the server, where its extension runs: says what it says, shows the address to open and the code to type there,
// tells a person on another computer how the browser comes back to the server, asks what it asks, and answers what the account keeps
func run(client signinsv1connect.SignInServiceClient, method *signinsv1.Method, kind string) func(p *credentials.Prompter) (credentials.Signed,
	error) {
	return func(p *credentials.Prompter) (credentials.Signed, error) {
		ctx, cancel := context.WithCancel(p.Ctx)
		defer cancel()
		stream, err := client.Start(ctx, &signinsv1.StartRequest{Profile: p.Profile, Extension: method.GetExtension(), Method: method.GetName(),
			Provider: kind, Settings: p.Settings, Remote: credentials.Remote()})
		if err != nil {
			return credentials.Signed{}, err
		}
		defer stream.Close()
		tunnelled := false
		for {
			step, err := stream.Receive()
			switch {
			case errors.Is(err, io.EOF):
				return credentials.Signed{}, errors.New("The sign-in ended before it signed in.")
			case err != nil && p.Ctx.Err() != nil:
				return credentials.Signed{}, credentials.ErrCancelled
			case err != nil:
				return credentials.Signed{}, err
			}
			for _, line := range step.GetSay() {
				p.Say("%s", line)
			}
			// A browser on another computer comes back to the server through a tunnel, said once before the address to open
			if redirect := step.GetRedirect(); redirect != "" && !tunnelled {
				tunnelled = true
				p.Tunnel(redirect)
			}
			if step.GetLink() != "" || step.GetCode() != "" {
				p.Instructions(step.GetLink(), step.GetCode())
			}
			switch {
			case step.GetDone() && step.GetError() != "":
				return credentials.Signed{}, errors.New(step.GetError())
			case step.GetDone():
				return credentials.Signed{Fields: step.GetFields().AsMap(), Identity: step.GetIdentity()}, nil
			case step.GetAsk() != "":
				answer, ok := p.Ask(step.GetAsk(), step.GetSecret())
				if !ok {
					client.Cancel(context.WithoutCancel(ctx), &signinsv1.CancelRequest{Profile: p.Profile, Id: step.GetId()})
					return credentials.Signed{}, credentials.ErrCancelled
				}
				_, err := client.Answer(ctx, &signinsv1.AnswerRequest{Profile: p.Profile, Id: step.GetId(), Text: answer,
					Question: step.GetQuestion()})
				if err != nil {
					return credentials.Signed{}, err
				}
			}
		}
	}
}
