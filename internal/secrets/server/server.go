package server

import (
	"context"
	"maps"
	"slices"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config  *config.Config
	secrets *secrets.Secrets
}

func Register(srv *server.Server, cfg *config.Config, host *secrets.Secrets) {
	srv.Register(&service{config: cfg, secrets: host})
}

func (s *service) Mount(services *connect.Server) {
	secretsv1connect.RegisterSecretServiceHandler(services, s)
}

// Guards keeps to the user what writing the secrets settings through ConfigService.Set keeps to the user, and what loads a store's
// secrets past them: turning a store on or off, mapping a variable to a store, changing which store wins, and a preview, which fetches
// from any store, enabled or not, running a command store's command, and can apply what it fetched. An agent process never calls them,
// and a program nothing shows to be the user's waits for the user's word. Unmapping a variable and forgetting a token only take away.
func (s *service) Guards() map[string]string {
	return map[string]string{
		secretsv1connect.SecretServiceSwitchProcedure:  server.CanLower,
		secretsv1connect.SecretServiceBindProcedure:    server.CanLower,
		secretsv1connect.SecretServiceReorderProcedure: server.CanLower,
		secretsv1connect.SecretServicePreviewProcedure: server.CanLower,
	}
}

// refuse wraps a validation or precondition error for RPC callers.
func refuse(err error) error {
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// sources evaluates store states alongside running pass (Report or Reset) and returns a SourcesResponse.
func (s *service) sources(ctx context.Context, cfg *config.Config, fresh bool, pass func() secrets.Report) *secretsv1.SourcesResponse {
	asked, states, report := s.secrets.States(ctx, cfg, fresh, pass)
	done := map[string]secrets.SourceReport{}
	for _, source := range report.Sources {
		done[source.Name] = source
	}
	response := &secretsv1.SourcesResponse{Conflicts: report.Conflicts}
	for i, source := range asked {
		spec := source.Spec()
		state := states[i]
		message := &secretsv1.Source{Name: spec.Name, Label: spec.Label, Shape: spec.Shape, Enabled: state.On, Needs: state.Needs, Lacks: state.Lacks,
			Fills: int32(state.Fills), Section: secretsconfig.Section(spec.Name), Scheme: spec.Scheme, Example: spec.Example, Find: spec.Find, TokenEnv: state.TokenEnv,
			TokenSet: state.TokenSet}
		// Return unexpanded references so edits preserve ${NAME} syntax.
		if spec.Shape == secrets.Mapped {
			bindings := s.secrets.WrittenBindings(cfg, spec.Name)
			for _, variable := range slices.Sorted(maps.Keys(bindings)) {
				message.Bindings = append(message.Bindings, &secretsv1.Binding{Variable: variable, Reference: bindings[variable]})
			}
		}
		if got, ok := done[spec.Name]; ok {
			message.Applied, message.Existing, message.Claimed, message.Protected, message.Invalid = got.Applied, got.Existing, got.Claimed, got.Protected, got.Invalid
			message.Error, message.Kind, message.Warnings = got.Result.Error, string(got.Result.Kind), got.Result.Warnings
			message.Remedy = s.secrets.Remedy(cfg, spec, got.Result.Kind)
		}
		response.Sources = append(response.Sources, message)
	}
	return response
}

func (s *service) Sources(ctx context.Context, request *secretsv1.SourcesRequest) (*secretsv1.SourcesResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetBare() {
		response := &secretsv1.SourcesResponse{}
		for _, source := range s.secrets.Asked(cfg) {
			spec := source.Spec()
			response.Sources = append(response.Sources, &secretsv1.Source{Name: spec.Name, Label: spec.Label, Shape: spec.Shape,
				Section: secretsconfig.Section(spec.Name)})
		}
		return response, nil
	}
	return s.sources(ctx, cfg, false, func() secrets.Report { return s.secrets.Report(cfg) }), nil
}

func (s *service) Reload(ctx context.Context, request *secretsv1.ReloadRequest) (*secretsv1.SourcesResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.sources(ctx, cfg, true, func() secrets.Report { return s.secrets.Reset(cfg) }), nil
}

// label returns the display label for the named store, falling back to name.
func (s *service) label(cfg *config.Config, name string) string {
	if source, ok := s.secrets.Source(cfg, name); ok {
		return source.Spec().Label
	}
	return name
}

func (s *service) Switch(ctx context.Context, request *secretsv1.SwitchRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.secrets.Switch(cfg, request.GetName(), request.GetOn()); err != nil {
		return nil, refuse(err)
	}
	if request.GetOn() {
		return &secretsv1.ChangeResponse{Note: s.label(cfg, request.GetName()) + " is now On."}, nil
	}
	return &secretsv1.ChangeResponse{Note: s.label(cfg, request.GetName()) + " is now Off."}, nil
}

func (s *service) Bind(ctx context.Context, request *secretsv1.BindRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := request.GetName()
	if err := s.secrets.Bind(cfg, name, request.GetVariable(), request.GetReference()); err != nil {
		return nil, refuse(err)
	}
	note := s.label(cfg, name) + " now maps " + request.GetVariable() + "."
	if !s.secrets.Enabled(cfg, name) {
		note = s.label(cfg, name) + " will map " + request.GetVariable() + " once enabled."
	}
	return &secretsv1.ChangeResponse{Note: note}, nil
}

func (s *service) Unbind(ctx context.Context, request *secretsv1.UnbindRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	removed, err := s.secrets.Unbind(cfg, request.GetName(), request.GetVariable())
	if err != nil {
		return nil, refuse(err)
	}
	if !removed {
		return nil, connect.NewError(connect.CodeNotFound, s.label(cfg, request.GetName())+" does not map "+request.GetVariable()+".")
	}
	return &secretsv1.ChangeResponse{Note: s.label(cfg, request.GetName()) + " no longer maps " + request.GetVariable() + "."}, nil
}

func (s *service) Reorder(ctx context.Context, request *secretsv1.ReorderRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.secrets.Reorder(cfg, request.GetNames()); err != nil {
		return nil, refuse(err)
	}
	var labels []string
	for _, source := range s.secrets.Asked(cfg) {
		labels = append(labels, source.Spec().Label)
	}
	return &secretsv1.ChangeResponse{Note: "Updated store lookup order: " + strs.And(labels) + "."}, nil
}

func (s *service) Forget(ctx context.Context, request *secretsv1.ForgetRequest) (*secretsv1.ChangeResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	removed, err := s.secrets.Forget(cfg, request.GetName())
	if err != nil {
		return nil, refuse(err)
	}
	if !removed {
		return nil, connect.NewError(connect.CodeNotFound, "No token for "+s.label(cfg, request.GetName())+" found in your keys file.")
	}
	return &secretsv1.ChangeResponse{Note: "Removed the " + s.label(cfg, request.GetName()) + " token from your keys file."}, nil
}

func (s *service) Preview(ctx context.Context, request *secretsv1.PreviewRequest) (*secretsv1.PreviewResponse, error) {
	cfg, err := server.ProfileHere(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	outcomes, warnings, err := s.secrets.Preview(ctx, cfg, request.GetName(), request.GetApply())
	if err != nil {
		return nil, refuse(err)
	}
	response := &secretsv1.PreviewResponse{Warnings: warnings}
	for _, outcome := range outcomes {
		response.Outcomes = append(response.Outcomes, &secretsv1.Outcome{Name: outcome.Name, Action: outcome.Action})
	}
	return response, nil
}
