package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	doctorconfig "github.com/nickheyer/icebath/v2/internal/doctor/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Terminal checks (shortcuts, notifications, image rendering) only work in the process that
// owns the terminal. A window connected to another process's server keeps a DoctorWindowService.Asks
// stream open. Whenever that server runs doctor RPCs or /doctor for the window, it queries the
// window for its check plan, then runs each check and repair over the stream. Window checks appear
// alongside server checks, dismissals live on the server, and any unresponsive window produces a
// failing finding instead of being silently omitted. Requests without a window or without an active
// stream run only on the server.

// windows queries connected windows for their local terminal checks.
type windows struct {
	doctor *doctor.Doctor
	asks   server.Asks[*doctorv1.Ask, *doctorv1.AnswerRequest]
}

// windowCheck is the synthetic check name used when a window's checks cannot be fetched.
const windowCheck = "window.checks"

// windowGrace extends the server timeout past the window's own timeout so timeout findings from
// the window arrive before the server gives up.
const windowGrace = 5 * time.Second

var statusOf = sync.OnceValue(func() map[doctorv1.Status]doctor.Status {
	return map[doctorv1.Status]doctor.Status{doctorv1.Status_STATUS_GOOD: doctor.Good, doctorv1.Status_STATUS_NOTE: doctor.Note,
		doctorv1.Status_STATUS_WARN: doctor.Warn, doctorv1.Status_STATUS_FAIL: doctor.Fail}
})

var reachOf = sync.OnceValue(func() map[doctorv1.Reach]doctor.Reach {
	return map[doctorv1.Reach]doctor.Reach{doctorv1.Reach_REACH_LOCAL: doctor.Local, doctorv1.Reach_REACH_ONLINE: doctor.Online,
		doctorv1.Reach_REACH_LIVE: doctor.Live}
})

// Asks streams doctor requests to the calling window until it closes the stream. Headers are sent
// after registration so subsequent calls from the window include its checks.
func (s *service) Asks(ctx context.Context, _ *doctorv1.AsksRequest, out doctorv1connect.DoctorWindowServiceAsksServerStream) error {
	window := server.WindowID(ctx)
	if window == "" {
		return connect.NewError(connect.CodeFailedPrecondition, "Only a terminal window can run terminal checks.")
	}
	asks, gone, done := s.windows.asks.Open(window)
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

// Answer receives the calling window's response to a single ask.
func (s *service) Answer(ctx context.Context, request *doctorv1.AnswerRequest) (*doctorv1.AnswerResponse, error) {
	return &doctorv1.AnswerResponse{Gone: s.windows.asks.Answer(server.WindowID(ctx), request.GetId(), request)}, nil
}

// Offers declares the "doctor" capability so connected windows know to open an Asks stream.
func (s *service) Offers() server.Offers {
	return server.Offers{Requests: []string{"doctor"}}
}

// ask sends a single doctor request to window and waits for its answer.
func (w *windows) ask(ctx context.Context, window string, run *doctorv1.RunRequest, planOnly bool) (*doctorv1.AnswerRequest, error) {
	return w.asks.Ask(ctx, window,
		func(id string) *doctorv1.Ask { return &doctorv1.Ask{Id: id, Run: run, PlanOnly: planOnly} },
		func(id string) *doctorv1.Ask { return &doctorv1.Ask{Id: id, Ended: true} })
}

// join augments ask with checks from the calling window if it has an active Asks stream.
// It requests the window's full check list regardless of filters so unknown-filter validation works
// across both server and window checks. Timeouts, errors, or invalid check definitions produce a
// single failing finding under windowCheck.
func (w *windows) join(ctx context.Context, cfg *config.Config, ask doctor.Ask) doctor.Ask {
	window := server.WindowID(ctx)
	if w == nil || !w.asks.Listening(window) {
		return ask
	}
	limit := cfg.GetDuration(doctorconfig.Timeout)
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	answer, err := w.ask(bounded, window, &doctorv1.RunRequest{Profile: cfg.Profile(), Live: true}, true)
	if errors.Is(err, server.ErrNoWindow) {
		// The window closed its stream in the meantime, so fall back to server-only checks.
		return ask
	}
	ask.Joined = true
	switch {
	case err != nil && ctx.Err() != nil:
		// The parent request was cancelled.
		return ask
	case err != nil:
		ask.Extra = []doctor.Check{failing("The window did not report its checks within "+strs.Span(limit),
			"Run the checks again. If the window still does not respond, restart it.", "late")}
		return ask
	case answer.GetError() != "":
		ask.Extra = []doctor.Check{failing(strings.TrimRight(answer.GetError(), "."), "", "refused")}
		return ask
	}
	taken := map[string]bool{}
	for _, check := range w.doctor.Registry.Checks(cfg) {
		taken[check.Name] = taken[check.Name] || !check.Window
	}
	var refused []string
	reached := reachOf()
	for _, sent := range answer.GetPlan().GetChecks() {
		check := doctor.Check{Name: sent.GetName(), Title: sent.GetTitle(), Area: doctor.Area(sent.GetArea()), Order: int(sent.GetOrder()),
			Reach: reached[sent.GetReach()], Window: true, Grace: windowGrace}
		check.Limit = cfg.GetDuration(doctorconfig.Timeout) + windowGrace
		if check.Reach == doctor.Live {
			check.Limit = cfg.GetDuration(doctorconfig.LiveTimeout) + windowGrace
		}
		check.Run = w.run(window, check.Name)
		if check.Problem() != "" || taken[check.Name] || check.Name == windowCheck {
			refused = append(refused, strs.Typed(strs.Head(sent.GetName(), 80)))
			continue
		}
		taken[check.Name] = true
		ask.Extra = append(ask.Extra, check)
	}
	if len(refused) > 0 {
		ask.Extra = append(ask.Extra, failing("The window sent "+strs.Count(len(refused), "check")+" that doctor cannot run: "+
			strs.And(refused), "This is a client error. Update the client and server to the same version.", "unusable"))
	}
	return ask
}

// failing creates a synthetic windowCheck with one failing finding explaining what went wrong.
func failing(text, fix, key string) doctor.Check {
	finding := doctor.Finding{Status: doctor.Fail, Text: text, Fix: fix, Key: key}
	return doctor.Check{Name: windowCheck, Title: "Window checks", Area: doctor.AreaSystem, Order: 70, Window: true,
		Run: func(context.Context, *config.Config) ([]doctor.Finding, error) { return []doctor.Finding{finding}, nil }}
}

// run returns a check runner that executes check name on window and wires each repairable finding
// back to a remote repair ask.
func (w *windows) run(window, name string) func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	return func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
		profile := cfg.Profile()
		answer, err := w.ask(ctx, window, &doctorv1.RunRequest{Profile: profile, Only: []string{name}, Live: true}, false)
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
				finding := doctor.Finding{Status: named[sent.GetStatus()], Text: sent.GetText(), Detail: sent.GetDetail(), Fix: sent.GetFix(),
					Key: strings.TrimPrefix(ref, name+"/")}
				if sent.GetRepairable() {
					finding.Repair = w.repair(window, profile, ref)
				}
				findings = append(findings, finding)
			}
			return findings, nil
		}
		return nil, errors.New("the window did not run the check")
	}
}

// repair returns a repair callback that asks window to fix finding ref.
func (w *windows) repair(window, profile, ref string) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		answer, err := w.ask(ctx, window, &doctorv1.RunRequest{Profile: profile, Repair: true, Finding: ref, Live: true}, false)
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
		return "The window found nothing left to repair", nil
	}
}

// unanswered translates ErrNoWindow into a descriptive disconnect error.
func unanswered(err error) error {
	if errors.Is(err, server.ErrNoWindow) {
		return errors.New("the window closed before responding")
	}
	return err
}

// Window runs the client side of DoctorWindowService for a window connected to a remote server.
// Until ctx is cancelled, it maintains an Asks stream over conn, runs local window checks
// (doctor.Check.Window) for each request, and returns their plan and results. Cancelled asks
// stop immediately (including in-progress repairs) without sending a response. profile resolves
// profile configs from the window's settings folder, and ready is called once the first stream
// registers or fails permanently.
func Window(ctx context.Context, conn *connect.Client, dr *doctor.Doctor, profile func(name string) (*config.Config, error), ready func()) {
	client := doctorv1connect.NewDoctorWindowServiceClient(conn)
	server.Answering(ctx,
		func(ctx context.Context) (doctorv1connect.DoctorWindowServiceAsksClientStream, error) {
			return client.Asks(ctx, &doctorv1.AsksRequest{})
		},
		func(ask *doctorv1.Ask) (string, bool) { return ask.GetId(), ask.GetEnded() },
		func(ctx context.Context, ask *doctorv1.Ask) {
			if answer := answered(ctx, ask, dr, profile); ctx.Err() == nil {
				client.Answer(ctx, answer)
			}
		}, ready)
}

// answered executes the window checks requested by ask and returns the populated AnswerRequest.
func answered(ctx context.Context, ask *doctorv1.Ask, dr *doctor.Doctor, profile func(name string) (*config.Config, error)) *doctorv1.AnswerRequest {
	out := &doctorv1.AnswerRequest{Id: ask.GetId()}
	request := ask.GetRun()
	cfg, err := profile(request.GetProfile())
	if err != nil {
		out.Error = strs.Full(err.Error())
		return out
	}
	asked := doctor.Ask{Only: request.GetOnly(), Live: request.GetLive(), Offline: request.GetOffline(), Repair: request.GetRepair(),
		Finding: request.GetFinding(), Window: true}
	plan, err := dr.Plan(cfg, asked)
	if err != nil {
		out.Error = strs.Full(err.Error())
		return out
	}
	said := lang.Of(ctx)
	out.Plan = planned(said, plan)
	if ask.GetPlanOnly() {
		return out
	}
	// Run reports one check result at a time.
	if _, err := dr.Run(ctx, cfg, asked, func(result doctor.Result) { out.Results = append(out.Results, resulted(said, result)) }); err != nil &&
		ctx.Err() == nil {
		out.Error = strs.Full(err.Error())
	}
	return out
}
