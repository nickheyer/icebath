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

// listWait is the timeout for fetching extension sign-in methods when opening the providers view.
const listWait = 3 * time.Second

// connectors registers extension sign-in options on the providers view.
type connectors struct{}

func Register(ways *providerapp.Registry) {
	ways.Register(connectors{})
}

// Connectors returns provider connectors for providers supported by profile extension sign-ins.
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

// run executes an interactive sign-in flow against the server and prompts the user as needed.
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
				return credentials.Signed{}, errors.New("Sign-in stream closed before completion.")
			case err != nil && p.Ctx.Err() != nil:
				return credentials.Signed{}, credentials.ErrCancelled
			case err != nil:
				return credentials.Signed{}, err
			}
			for _, line := range step.GetSay() {
				p.Say("%s", line)
			}
			// Notify remote users once of the tunnel redirect URL before displaying login instructions.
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
