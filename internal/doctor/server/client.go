package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorconfig "github.com/lotekrelay/icebath/v2/internal/doctor/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Some facts only a client program can see: its permissions, its rendering, its own version and its connection. That program checks
// them in its own process. A client keeps a DoctorClientService.Asks stream open. Whenever the server runs doctor RPCs or /doctor for
// the client's window, it asks the client for its check plan, then runs each check and repair over the stream. Client checks appear
// beside server checks, dismissals live on the server, and a client that does not answer produces a failing finding, so its checks
// never go missing without a word. Requests without a window or without an open stream run only the server's checks.

// clients asks the client programs of connected windows for their own checks.
type clients struct {
	doctor *doctor.Doctor
	hub    *server.Windows
	asks   server.Asks[*doctorv1.Ask, *doctorv1.AnswerRequest]
}

// Await blocks until the client of window has an open DoctorClientService.Asks stream or ctx ends.
func (v *Verbs) Await(ctx context.Context, window string) error {
	if v == nil || v.clients == nil {
		return server.ErrNoClient
	}
	return v.clients.asks.Await(ctx, window)
}

// clientCheck is the synthetic check that reports a client that could not send its checks.
const clientCheck = "client.checks"

// clientGrace extends the server's time limits past the limits the client uses, so its timeout findings arrive before the server
// gives up.
const clientGrace = 5 * time.Second

var statusOf = sync.OnceValue(func() map[doctorv1.Status]doctor.Status {
	return map[doctorv1.Status]doctor.Status{doctorv1.Status_STATUS_GOOD: doctor.Good, doctorv1.Status_STATUS_NOTE: doctor.Note,
		doctorv1.Status_STATUS_WARN: doctor.Warn, doctorv1.Status_STATUS_FAIL: doctor.Fail}
})

var reachOf = sync.OnceValue(func() map[doctorv1.Reach]doctor.Reach {
	return map[doctorv1.Reach]doctor.Reach{doctorv1.Reach_REACH_LOCAL: doctor.Local, doctorv1.Reach_REACH_ONLINE: doctor.Online,
		doctorv1.Reach_REACH_LIVE: doctor.Live}
})

// Asks streams doctor requests to the calling client until it closes the stream. Headers are sent after registration, so the calls
// that follow include the client's checks.
func (s *service) Asks(ctx context.Context, _ *doctorv1.AsksRequest, out doctorv1connect.DoctorClientServiceAsksServerStream) error {
	window := server.WindowID(ctx)
	if window == "" {
		return connect.NewError(connect.CodeFailedPrecondition, "Only a client that identifies itself can run its own checks.")
	}
	if !s.clients.hub.Accepts(window, server.RequestDoctor) {
		return connect.NewError(connect.CodeFailedPrecondition, "This client did not declare support for doctor requests.")
	}
	asks, gone, done := s.clients.asks.Open(window)
	defer done()
	if err := out.SendHeaders(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-gone:
			return nil
		case ask := <-asks:
			if err := out.Send(ask); err != nil {
				return err
			}
		}
	}
}

// Answer receives the calling client's answer to one ask.
func (s *service) Answer(ctx context.Context, request *doctorv1.AnswerRequest) (*doctorv1.AnswerResponse, error) {
	window := server.WindowID(ctx)
	return s.answered.Once(ctx, window+"\x00"+request.GetId(), request.GetRequestId(), func() (*doctorv1.AnswerResponse, error) {
		return &doctorv1.AnswerResponse{Gone: s.clients.asks.Answer(window, request.GetId(), request)}, nil
	})
}

// Offers declares the doctor request kind, so the clients of connected windows know to open an Asks stream.
func (s *service) Offers() server.Offers {
	return server.Offers{Requests: []string{server.RequestDoctor}}
}

// ask sends one doctor request to the client of window, under the time limits set in the profile settings cfg, and waits for its
// answer.
func (c *clients) ask(ctx context.Context, cfg *config.Config, window string, run *doctorv1.RunRequest,
	planOnly bool) (*doctorv1.AnswerRequest, error) {
	if !c.hub.Accepts(window, server.RequestDoctor) {
		return nil, server.ErrNoClient
	}
	timeout := durationpb.New(cfg.GetDuration(doctorconfig.Timeout))
	live := durationpb.New(cfg.GetDuration(doctorconfig.LiveTimeout))
	repair := durationpb.New(cfg.GetDuration(doctorconfig.RepairTimeout))
	return c.asks.Ask(ctx, window,
		func(id string) *doctorv1.Ask {
			return &doctorv1.Ask{Id: id, Run: run, PlanOnly: planOnly, Timeout: timeout, LiveTimeout: live, RepairTimeout: repair}
		},
		func(id string) *doctorv1.Ask { return &doctorv1.Ask{Id: id, Ended: true} })
}

// join adds the calling client's checks to ask when that client keeps an Asks stream open. It asks for the client's full plan
// regardless of the filters, so an unknown filter is found among the server's checks and the client's checks alike. A late or
// failing client, or a check it sent that doctor cannot run, produces one failing finding under clientCheck.
func (c *clients) join(ctx context.Context, cfg *config.Config, ask doctor.Ask) doctor.Ask {
	window := server.WindowID(ctx)
	if c == nil || !c.hub.Accepts(window, server.RequestDoctor) || !c.asks.Listening(window) {
		return ask
	}
	limit := cfg.GetDuration(doctorconfig.Timeout)
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	answer, err := c.ask(bounded, cfg, window, &doctorv1.RunRequest{Profile: cfg.Profile(), Live: true}, true)
	if errors.Is(err, server.ErrNoClient) {
		// The client closed its stream in the meantime, so only the server's checks run.
		return ask
	}
	ask.Joined = true
	switch {
	case err != nil && ctx.Err() != nil:
		// The call that asked ended.
		return ask
	case err != nil:
		ask.Extra = []doctor.Check{failing("The client did not report its checks within "+strs.Span(limit),
			"Run the checks again. If the client still does not answer, restart it.", "late")}
		return ask
	case answer.GetError() != "":
		ask.Extra = []doctor.Check{failing(strings.TrimRight(answer.GetError(), "."), "", "refused")}
		return ask
	}
	taken := map[string]bool{}
	for _, check := range c.doctor.Registry.Checks(cfg) {
		taken[check.Name] = true
	}
	var refused []string
	reached := reachOf()
	for _, sent := range answer.GetPlan().GetChecks() {
		check := doctor.Check{Name: sent.GetName(), Title: sent.GetTitle(), Area: doctor.Area(sent.GetArea()), Order: int(sent.GetOrder()),
			Reach: reached[sent.GetReach()], Client: true, Grace: clientGrace}
		check.Limit = cfg.GetDuration(doctorconfig.Timeout) + clientGrace
		if check.Reach == doctor.Live {
			check.Limit = cfg.GetDuration(doctorconfig.LiveTimeout) + clientGrace
		}
		check.Run = c.run(window, check.Name)
		if check.Problem() != "" || taken[check.Name] || check.Name == clientCheck {
			refused = append(refused, strs.Typed(strs.Head(sent.GetName(), 80)))
			continue
		}
		taken[check.Name] = true
		ask.Extra = append(ask.Extra, check)
	}
	if len(refused) > 0 {
		ask.Extra = append(ask.Extra, failing("The client sent "+strs.Count(len(refused), "check")+" that doctor cannot run: "+
			strs.And(refused), "Update the client program, or report the problem to its makers.", "unusable"))
	}
	return ask
}

// failing returns the synthetic clientCheck with one failing finding that says what went wrong.
func failing(text, fix, key string) doctor.Check {
	finding := doctor.Finding{Status: doctor.Fail, Text: text, Fix: fix, Key: key}
	return doctor.Check{Name: clientCheck, Title: "Client checks", Area: doctor.AreaSystem, Order: 70, Client: true,
		Run: func(context.Context, *config.Config) ([]doctor.Finding, error) { return []doctor.Finding{finding}, nil }}
}

// run returns a check runner that asks the client of window to run check name, and that routes each repairable finding back to
// that client as a repair ask.
func (c *clients) run(window, name string) func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	return func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
		answer, err := c.ask(ctx, cfg, window, &doctorv1.RunRequest{Profile: cfg.Profile(), Only: []string{name}, Live: true}, false)
		switch {
		case err != nil:
			return nil, unanswered(err)
		case answer.GetError() != "":
			return []doctor.Finding{{Status: doctor.Fail, Text: strings.TrimRight(answer.GetError(), "."), Key: "refused"}}, nil
		}
		named := statusOf()
		for _, result := range answer.GetResults() {
			if result.GetCheck().GetName() != name {
				continue
			}
			findings := make([]doctor.Finding, 0, len(result.GetFindings()))
			for _, sent := range result.GetFindings() {
				ref := sent.GetRef()
				finding := doctor.Finding{Status: named[sent.GetStatus()], Text: sent.GetText(), Detail: sent.GetDetail(),
					Fix: sent.GetFix(), Key: strings.TrimPrefix(ref, name+"/")}
				if sent.GetRepairable() {
					finding.Repair = c.repair(cfg, window, ref)
				}
				findings = append(findings, finding)
			}
			return findings, nil
		}
		return nil, errors.New("the client did not run the check")
	}
}

// repair returns a repair callback that asks the client of window to repair finding ref.
func (c *clients) repair(cfg *config.Config, window, ref string) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		answer, err := c.ask(ctx, cfg, window, &doctorv1.RunRequest{Profile: cfg.Profile(), Repair: true, Finding: ref, Live: true}, false)
		switch {
		case err != nil:
			return "", unanswered(err)
		case answer.GetError() != "":
			return "", errors.New(answer.GetError())
		}
		for _, result := range answer.GetResults() {
			for _, repaired := range result.GetRepairs() {
				if repaired.GetRef() != ref {
					continue
				}
				if repaired.GetError() != "" {
					return "", errors.New(repaired.GetError())
				}
				return repaired.GetSaid(), nil
			}
		}
		return "The client found nothing left to repair", nil
	}
}

// unanswered turns ErrNoClient into an error that says the client left.
func unanswered(err error) error {
	if errors.Is(err, server.ErrNoClient) {
		return errors.New("the client closed before answering")
	}
	return err
}
