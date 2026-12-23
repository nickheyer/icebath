package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/server"
	migratev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
)

type service struct {
	config  *config.Config
	migrate *migrate.Migrate

	// Answers of the Clean requests that carried a request ID
	cleaned server.Receipts[*migratev1.CleanResponse]
}

// Register mounts the MigrateService RPC handler and returns the slash command Verbs handler.
func Register(host *server.Server, cfg *config.Config, mg *migrate.Migrate) *Verbs {
	host.Register(&service{config: cfg, migrate: mg})
	return &Verbs{migrate: mg}
}

func (s *service) Mount(services *connect.Server) {
	migratev1connect.RegisterMigrateServiceHandler(services, s)
}

// Guards keeps importing and undoing to the user: an import adds tool servers, scheduled jobs, hooks and keys to a profile, and an undo
// puts back the settings an import replaced, writes ConfigService.Set admits only with CanLower.
func (s *service) Guards() map[string]string {
	return map[string]string{
		migratev1connect.MigrateServiceApplyProcedure: server.CanLower,
		migratev1connect.MigrateServiceAgainProcedure: server.CanLower,
		migratev1connect.MigrateServiceUndoProcedure:  server.CanLower,
	}
}

// here refuses a caller that is not one of icebath's own clients on the computer that runs icebath, connected for the whole settings
// folder (server.Here). Finding, reading, comparing with or renaming another app's files happens on that computer, so a client
// elsewhere, such as a phone or a connection held to one profile, imports only an export it pastes, as /migrate and the first-run step
// allow it.
func here(ctx context.Context) error {
	if server.Here(ctx) {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, "Importing from another agent app's files reads them on the computer that "+
		"runs icebath, so it can only be done from an icebath client on that computer, connected for the whole settings folder. Paste "+
		"an export instead for a program that takes one.")
}

// allowed refuses a plan or import the caller may not make: one reading the computer that runs icebath (Reads) needs here, and the
// profile it goes into must be one the caller's connection reaches. It returns ask marked Elsewhere for a caller that is not here, so
// the pasted export it imports names no folder of that computer either.
func (s *service) allowed(ctx context.Context, ask migrate.Ask) (migrate.Ask, error) {
	ask.Elsewhere = !server.Here(ctx)
	if ask.Elsewhere && Reads(s.migrate, ask) {
		return ask, here(ctx)
	}
	if err := reached(ctx, ask.Into); err != nil {
		return ask, connect.NewError(connect.CodePermissionDenied, err.Error())
	}
	return ask, nil
}

func (s *service) Sources(ctx context.Context, request *migratev1.SourcesRequest) (*migratev1.SourcesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// Only a client on the computer that runs icebath has that computer searched for setups. A client elsewhere is shown the places the
	// profile's import record names, as Imports lists that record to it, so it still sees and can undo what was imported.
	listed := s.migrate.Recorded
	if server.Here(ctx) {
		listed = s.migrate.Found
	}
	found := map[string]migrate.Found{}
	for _, f := range listed(cfg) {
		found[f.Source.Name] = f
	}
	response := &migratev1.SourcesResponse{}
	for _, source := range s.migrate.Sources() {
		out := &migratev1.Source{Name: source.Name, Title: source.Title, About: source.About, Prompt: source.Prompt, Pasted: source.Pasted,
			Cleans: source.Clean != nil}
		for _, spot := range found[source.Name].Places {
			out.Places = append(out.Places, &migratev1.Place{Path: spot.Place.Path, Label: spot.Place.Label, Last: imported(cfg, spot.Last)})
		}
		for _, option := range source.Options {
			out.Options = append(out.Options, &migratev1.Option{Id: option.ID, Title: option.Title, About: option.About, Off: option.Off,
				Keys: option.Keys})
		}
		for _, preset := range source.Presets {
			out.Presets = append(out.Presets, &migratev1.Preset{Name: preset.Name, Title: preset.Title, Options: preset.Options})
		}
		for _, field := range source.Fields {
			out.Fields = append(out.Fields, &migratev1.Field{Name: field.Name, Title: field.Title, About: field.About, Folder: field.Folder})
		}
		response.Sources = append(response.Sources, out)
	}
	return response, nil
}

// Converts a recorded Import to its protobuf representation, or nil if empty.
func imported(cfg *config.Config, imp migrate.Import) *migratev1.Imported {
	if imp.ID == "" {
		return nil
	}
	out := &migratev1.Imported{Id: imp.ID, Source: imp.Source, Title: imp.Title, Place: imp.Place, At: timestamppb.New(imp.At),
		Snapshot: imp.Snapshot, State: imp.State, Folder: migrate.Folder(cfg, imp.ID), Keys: imp.Keys}
	if !imp.Undone.IsZero() {
		out.Undone = timestamppb.New(imp.Undone)
	}
	for _, held := range imp.Things {
		switch {
		case held.Landed != nil:
			out.Landed++
		case held.Failed != "":
			out.Failed++
		case held.Left:
			out.Left++
		}
	}
	return out
}

// Asked converts a protobuf Ask message into a migrate.Ask.
func Asked(ask *migratev1.Ask) migrate.Ask {
	out := migrate.Ask{Source: ask.GetSource(), Place: ask.GetPlace(), Text: ask.GetText(), With: ask.GetWith(), Without: ask.GetWithout(),
		Preset: ask.GetPreset(), Values: ask.GetValues(), Parts: ask.GetParts(), Keys: ask.GetKeys(), Settle: migrate.Settle(ask.GetSettle()),
		Into: ask.GetInto(), Anyway: ask.GetAnyway()}
	if len(ask.GetChoices()) > 0 {
		out.Choices = map[string]migrate.Choice{}
		for key, choice := range ask.GetChoices() {
			out.Choices[key] = migrate.Choice{Take: choice.GetTake(), Settle: migrate.Settle(choice.GetSettle())}
		}
	}
	return out
}

// Asking converts a migrate.Ask into its protobuf message, the inverse of Asked.
func Asking(ask migrate.Ask) *migratev1.Ask {
	out := &migratev1.Ask{Source: ask.Source, Place: ask.Place, Text: ask.Text, With: ask.With, Without: ask.Without, Preset: ask.Preset,
		Values: ask.Values, Parts: ask.Parts, Keys: ask.Keys, Settle: string(ask.Settle), Into: ask.Into, Anyway: ask.Anyway}
	if len(ask.Choices) > 0 {
		out.Choices = map[string]*migratev1.Choice{}
		for key, choice := range ask.Choices {
			out.Choices[key] = &migratev1.Choice{Take: choice.Take, Settle: string(choice.Settle)}
		}
	}
	return out
}

// edits maps an edit kind of the protocol to the plan edit it makes.
var edits = sync.OnceValue(func() map[migratev1.EditKind]migrate.Edit {
	return map[migratev1.EditKind]migrate.Edit{migratev1.EditKind_EDIT_KIND_TAKE: migrate.EditTake,
		migratev1.EditKind_EDIT_KIND_SETTLE: migrate.EditSettle, migratev1.EditKind_EDIT_KIND_PART: migrate.EditPart}
})

// Edit plans the Ask the request carries, applies the edit to it by the rules of the plan, and answers with the edited Ask and the plan
// it makes. Nothing is written: the Ask is the client's.
func (s *service) Edit(ctx context.Context, request *migratev1.EditRequest) (*migratev1.EditResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	edit, ok := edits()[request.GetKind()]
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the edit: take an item, settle its conflict, or turn its part on or off.")
	}
	ask, err := s.allowed(ctx, Asked(request.GetAsk()))
	if err != nil {
		return nil, err
	}
	plan, err := s.migrate.Plan(ctx, cfg, ask)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	said, err := ask.Edit(plan, edit, request.GetKey(), request.GetOption(), migrate.Settle(request.GetSettle()))
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	plan, err = s.migrate.Plan(ctx, cfg, ask)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &migratev1.EditResponse{Ask: Asking(ask), Plan: Planned(plan), Said: said}, nil
}

func (s *service) Plan(ctx context.Context, request *migratev1.PlanRequest) (*migratev1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	ask, err := s.allowed(ctx, Asked(request.GetAsk()))
	if err != nil {
		return nil, err
	}
	plan, err := s.migrate.Plan(ctx, cfg, ask)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return Planned(plan), nil
}

var states = sync.OnceValue(func() map[migrate.State]migratev1.State {
	return map[migrate.State]migratev1.State{migrate.Fresh: migratev1.State_STATE_NEW, migrate.Same: migratev1.State_STATE_SAME,
		migrate.Differs: migratev1.State_STATE_DIFFERS, migrate.Refused: migratev1.State_STATE_REFUSED}
})

var agains = sync.OnceValue(func() map[migrate.Again]migratev1.Again {
	return map[migrate.Again]migratev1.Again{migrate.First: migratev1.Again_AGAIN_UNSPECIFIED, migrate.Unchanged: migratev1.Again_AGAIN_UNCHANGED,
		migrate.Changed: migratev1.Again_AGAIN_CHANGED, migrate.Edited: migratev1.Again_AGAIN_EDITED, migrate.Dropped: migratev1.Again_AGAIN_DROPPED}
})

// Planned converts a migrate.Plan to its protobuf response with secrets masked.
func Planned(plan migrate.Plan) *migratev1.PlanResponse {
	response := &migratev1.PlanResponse{Source: plan.Source.Name, Title: plan.Source.Title, Place: &migratev1.Place{Path: plan.Place.Path,
		Label: plan.Place.Label}, Profile: plan.Profile, Made: plan.Made, Notes: plan.Notes, Left: plan.Left, Running: plan.Running,
		After: plan.After, Digest: plan.Digest}
	for _, kind := range migrate.Kinds() {
		response.Kinds = append(response.Kinds, &migratev1.Kind{Id: string(kind.ID), Title: kind.Title})
	}
	named := states()
	again := agains()
	for _, item := range plan.Items {
		thing, fit := item.Thing, item.Fit
		out := &migratev1.Item{Key: thing.Key, Kind: string(thing.Kind()), Title: thing.Title, From: thing.From, OptionId: thing.Option,
			Part: thing.Part, Secret: thing.Secret, Shown: thing.Shown(), Note: thing.Note, State: named[fit.State], Does: fit.Does,
			Held: fit.Held, Why: fit.Why, To: fit.To, Again: again[item.Again], Take: item.Take, Settle: string(item.Settle),
			Comes: item.Comes(), Ask: fit.Ask}
		if fit.Note != "" {
			out.Note = joined(out.Note, fit.Note)
		}
		for _, settle := range fit.Settles {
			out.Settles = append(out.Settles, string(settle))
		}
		response.Items = append(response.Items, out)
	}
	return response
}

// Joins two non-empty strings with a space.
func joined(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + " " + b
}

// Buffers stream send errors and cancels the operation on failure.
type streamed struct {
	send func(*migratev1.ApplyResponse) error
	err  error
	stop context.CancelFunc
}

func (s *streamed) progress(line string, outcome *migrate.Outcome) {
	if s.err != nil {
		return
	}
	response := &migratev1.ApplyResponse{}
	if outcome != nil {
		response.Kind = &migratev1.ApplyResponse_Outcome{Outcome: &migratev1.Outcome{Key: outcome.Key, Title: outcome.Title,
			Kind: string(outcome.Kind), Said: outcome.Said, Failed: outcome.Failed}}
	} else {
		response.Kind = &migratev1.ApplyResponse_Line{Line: line}
	}
	if s.err = s.send(response); s.err != nil {
		s.stop()
	}
}

// Maps migrate.Busy to CodeAborted (allowing force-retry) and other errors to CodeFailedPrecondition.
func refused(err error) error {
	if _, ok := errors.AsType[*migrate.Busy](err); ok {
		return connect.NewError(connect.CodeAborted, err.Error())
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// Sends the final operation result or maps errors to Connect RPC status codes.
func (s *streamed) end(result migrate.Result, err error) error {
	switch {
	case s.err != nil:
		return s.err
	case err != nil && errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, "Operation canceled before completion. Items already imported remain in the record.")
	case err != nil:
		return refused(err)
	}
	return s.send(&migratev1.ApplyResponse{Kind: &migratev1.ApplyResponse_Result{Result: &migratev1.Result{Id: result.ID,
		Profile: result.Profile, Snapshot: result.Snapshot, Folder: result.Folder, Done: int32(len(result.Outcomes) - result.Failed),
		Failed: int32(result.Failed)}}})
}

func (s *service) Apply(ctx context.Context, request *migratev1.ApplyRequest, stream migratev1connect.MigrateServiceApplyServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	ask, err := s.allowed(ctx, Asked(request.GetAsk()))
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	out := &streamed{send: stream.Send, stop: stop}
	result, err := s.migrate.Apply(ctx, cfg, ask, request.GetDigest(), out.progress)
	// A person imports what they selected, and a plan with nothing selected imports nothing, which they asked for by mistake.
	if err == nil && out.err == nil && len(result.Outcomes) == 0 {
		return connect.NewError(connect.CodeFailedPrecondition, "No item of the plan is selected, so nothing was imported. Take an item "+
			"first, or add --take <key> to /migrate run.")
	}
	return out.end(result, err)
}

// Watch sends every import and renamed source folder of the profile's record, then listed, then each change to the record as the
// record is written, until the client disconnects.
func (s *service) Watch(ctx context.Context, request *migratev1.WatchRequest, stream migratev1connect.MigrateServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wake := make(chan struct{}, 1)
	defer s.migrate.Listen(func(profile string) {
		if profile != cfg.Profile() {
			return
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	})()
	sent := map[string]*migratev1.Imported{}
	cleaned := map[string]bool{}
	listed := false
	for {
		record, err := migrate.Read(cfg)
		if err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		held := map[string]bool{}
		for _, imp := range record.Imports {
			held[imp.ID] = true
			out := imported(cfg, imp)
			if before, ok := sent[imp.ID]; ok && proto.Equal(before, out) {
				continue
			}
			if err := stream.Send(&migratev1.WatchResponse{Event: &migratev1.WatchResponse_Imported{Imported: out}}); err != nil {
				return err
			}
			sent[imp.ID] = out
		}
		for id := range sent {
			if held[id] {
				continue
			}
			if err := stream.Send(&migratev1.WatchResponse{Event: &migratev1.WatchResponse_Removed{Removed: id}}); err != nil {
				return err
			}
			delete(sent, id)
		}
		for _, aside := range record.Cleaned {
			key := aside.Source + "\x00" + aside.From + "\x00" + aside.To + "\x00" + aside.At.String()
			if cleaned[key] {
				continue
			}
			if err := stream.Send(&migratev1.WatchResponse{Event: &migratev1.WatchResponse_Cleaned{Cleaned: &migratev1.Aside{
				Source: aside.Source, From: aside.From, To: aside.To, At: timestamppb.New(aside.At)}}}); err != nil {
				return err
			}
			cleaned[key] = true
		}
		if !listed {
			if err := stream.Send(&migratev1.WatchResponse{Event: &migratev1.WatchResponse_Listed{Listed: true}}); err != nil {
				return err
			}
			listed = true
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
	}
}

func (s *service) Again(ctx context.Context, request *migratev1.AgainRequest, stream migratev1connect.MigrateServiceAgainServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	if err := here(ctx); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	out := &streamed{send: stream.Send, stop: stop}
	result, err := s.migrate.Again(ctx, cfg, request.GetSource(), request.GetPlace(), request.GetAnyway(), out.progress)
	return out.end(result, err)
}

// Undo reverts an import in the request's profile from the import record and that profile's snapshot, reading no file of another app,
// so any caller that reaches the profile may undo what was imported into it.
func (s *service) Undo(ctx context.Context, request *migratev1.UndoRequest, stream migratev1connect.MigrateServiceUndoServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	out := &streamed{send: stream.Send, stop: stop}
	result, err := s.migrate.Undo(ctx, cfg, request.GetSource(), request.GetPlace(), request.GetId(), out.progress)
	return out.end(result, err)
}

func (s *service) Clean(ctx context.Context, request *migratev1.CleanRequest) (*migratev1.CleanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := here(ctx); err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	scope := cfg.Profile() + "\x00" + request.GetSource() + "\x00" + request.GetPlace()
	return s.cleaned.Once(ctx, scope, key, func() (*migratev1.CleanResponse, error) {
		// A folder a request with a request ID started to move is moved and recorded when its caller leaves, so the request sent again
		// gets the answer.
		ctx := ctx
		if key != "" {
			ctx = context.WithoutCancel(ctx)
		}
		cleaned, err := s.migrate.Clean(ctx, cfg, request.GetSource(), request.GetPlace(), request.GetDry(), request.GetAnyway())
		if err != nil {
			return nil, refused(err)
		}
		return &migratev1.CleanResponse{To: cleaned.To, Held: cleaned.Held, Dry: request.GetDry()}, nil
	})
}

func (s *service) Imports(ctx context.Context, request *migratev1.ImportsRequest) (*migratev1.ImportsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	record, err := migrate.Read(cfg)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	response := &migratev1.ImportsResponse{}
	if request.GetLook() {
		// Looking compares each import with the other app's files on the computer that runs icebath.
		if err := here(ctx); err != nil {
			return nil, err
		}
		standings, err := s.migrate.Standings(ctx, cfg)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		for _, standing := range standings {
			response.Imports = append(response.Imports, &migratev1.Standing{Last: imported(cfg, standing.Import), Gone: standing.Gone,
				Changed: int32(standing.Changed), Fresh: int32(standing.Fresh), Edited: int32(standing.Edited)})
		}
	} else {
		for _, imp := range record.Places() {
			last, ok := record.Last(imp.Source, imp.Place)
			if !ok {
				last = imp
			}
			response.Imports = append(response.Imports, &migratev1.Standing{Last: imported(cfg, last)})
		}
	}
	for _, aside := range record.Cleaned {
		response.Cleaned = append(response.Cleaned, &migratev1.Aside{Source: aside.Source, From: aside.From, To: aside.To,
			At: timestamppb.New(aside.At)})
	}
	return response, nil
}
