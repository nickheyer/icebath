package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// account returns the provider's account for a listing: its credential source or the reason it has no credential, what blocks it, whether
// requests use it now, which account using selects, and its position in the rotation. Its credential is read once through look, and its
// settings are shown the way the user wrote them.
func (s *service) account(instance provider.Instance, name, using string, look *credentials.Look) *providerv1.Account {
	account := credentials.Of(instance, name)
	found, _ := look.Credential(account)
	found = sourced(account, found)
	state, resets := look.State(account)
	status := look.Status(account)
	reason := status.Reason
	if message := strs.Line(status.Message); message != "" {
		reason = strings.TrimSpace(reason + ": " + message)
	}
	message := &providerv1.Account{
		Name:             name,
		Title:            instance.AccountTitle(name),
		Section:          account.Fields.Prefix(),
		Active:           using != "" && name == using,
		CredentialOrigin: origins[found.Origin],
		CredentialSource: found.Source,
		Auth:             string(signsIn(instance, found)),
		Missing:          look.Missing(account),
		Status:           state,
		Reason:           strings.TrimPrefix(reason, ": "),
		Identity:         shownIdentity(found),
		Fingerprint:      credentials.Fingerprint(found.APIKey),
		Rotate:           account.Fields.GetBool(providerconfig.InRotation),
		Priority:         int32(account.Fields.GetInt(providerconfig.Priority)),
		KeyEnv:           account.Fields.WrittenString(providerconfig.KeyEnv),
		Renewable:        !found.Expires.IsZero() || found.Origin == credentials.Command,
		Program:          strings.TrimSpace(account.Fields.WrittenString(providerconfig.Program)),
	}
	if !resets.IsZero() {
		message.Resets = timestamppb.New(resets)
	}
	if !found.Expires.IsZero() {
		message.Expires = timestamppb.New(found.Expires)
	}
	message.State, message.Standing = accountState(instance, message, found)
	return message
}

// Who a credential signs in as, as a listing shows it. Never for a key a command prints, whose identity is the command itself, which may
// carry a secret
func shownIdentity(found credentials.Credential) string {
	if found.Origin == credentials.Command {
		return ""
	}
	return found.Identity
}

// The credential as a listing names where it came from: the variable an account's settings name for its key named as they write it, every
// ${NAME} kept
func sourced(account credentials.Account, found credentials.Credential) credentials.Credential {
	if linked := strings.TrimSpace(account.Fields.GetString(providerconfig.KeyEnv)); linked != "" && found.Source == linked {
		found.Source = cmp.Or(strings.TrimSpace(account.Fields.WrittenString(providerconfig.KeyEnv)), linked)
	}
	return found
}

// Account of the provider by name, of the default profile's provider for one that borrows that profile's accounts. For none, the one that
// requests go out with now, otherwise the one its choice names
func (s *service) named(ctx context.Context, profile, name, account string) (provider.Instance, credentials.Account, error) {
	asked, owner, _, err := s.holder(ctx, profile, name)
	if err != nil {
		return asked, credentials.Account{}, err
	}
	if account != "" && !slices.Contains(owner.Accounts, account) {
		return asked, credentials.Account{}, connect.NewError(connect.CodeNotFound, asked.Label()+" has no account named "+account+".")
	}
	if account == "" {
		if viewed, err := s.credentials.View(asked, "", "", s.transports.Factories()); err == nil {
			return asked, viewed.Account, nil
		}
		return asked, credentials.Of(asked, ""), nil
	}
	return asked, credentials.Of(owner, account), nil
}

// Renews the sign-in of an account now, of the default profile's provider for one this provider borrows, and forgets what its old token ran
// into
func (s *service) Renew(ctx context.Context, request *providerv1.RenewRequest) (*providerv1.RenewResponse, error) {
	asked, account, err := s.named(ctx, request.GetProfile(), request.GetProvider(), request.GetAccount())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.credentials.Refresh(ctx, account, true); err != nil {
		code := connect.CodeFailedPrecondition
		if errors.Is(err, credentials.ErrNotRenewable) {
			code = connect.CodeUnimplemented
		}
		return nil, connect.NewError(code, err.Error())
	}
	if _, err := s.credentials.Reset(account); err != nil {
		return nil, err
	}
	if account.Name == "" {
		return &providerv1.RenewResponse{}, nil
	}
	owner, ok := s.providers.Instance(account.Provider.Settings.Config(), account.Provider.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, asked.Label()+" has no account named "+account.Name+".")
	}
	if lentFrom(asked, owner) == "" {
		asked = owner
	}
	return &providerv1.RenewResponse{Account: s.shown(asked, owner, account.Name, s.credentials.Look())}, nil
}

// Forgets the limits accounts of the provider ran into, of the default profile's provider for those this provider borrows
func (s *service) Reset(ctx context.Context, request *providerv1.ResetRequest) (*providerv1.ResetResponse, error) {
	asked, owner, _, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	names := owner.Accounts
	if name := request.GetAccount(); name != "" {
		if !slices.Contains(names, name) {
			return nil, connect.NewError(connect.CodeNotFound, asked.Label()+" has no account named "+name+".")
		}
		names = []string{name}
	}
	response := &providerv1.ResetResponse{}
	for _, name := range names {
		cleared, err := s.credentials.Reset(credentials.Of(owner, name))
		if err != nil {
			return nil, err
		}
		if cleared {
			response.Cleared++
		}
	}
	return response, nil
}

func (s *service) MoveAccount(ctx context.Context, request *providerv1.MoveAccountRequest) (*providerv1.MoveAccountResponse, error) {
	_, owner, cfg, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	place, err := s.providers.MoveAccount(cfg, owner.ID, request.GetAccount(), int(request.GetPriority()))
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	return &providerv1.MoveAccountResponse{Priority: int32(place)}, nil
}

func (s *service) RenameAccount(ctx context.Context, request *providerv1.RenameAccountRequest) (*providerv1.RenameAccountResponse, error) {
	asked, owner, cfg, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	name, err := s.providers.RenameAccount(ctx, cfg, owner.ID, request.GetAccount(), request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	renamed, ok := s.providers.Instance(cfg, owner.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "The profile "+cfg.Profile()+" has no provider named "+owner.ID+".")
	}
	if lentFrom(asked, renamed) == "" {
		asked = renamed
	}
	return &providerv1.RenameAccountResponse{Account: s.shown(asked, renamed, name, s.credentials.Look())}, nil
}

// Whether the provider is ready, by the one test every screen and the agent use, and with what: how it signs in, the account and where its
// credential comes from, as whom, until when, the header its key goes in, and what its kind adds. Why not when it is not. A key a command
// prints counts without the command being run, and a provider turned off is never asked who its sign-in is
func (s *service) Status(ctx context.Context, request *providerv1.StatusRequest) (*providerv1.StatusResponse, error) {
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	account := credentials.Of(instance, "")
	response := &providerv1.StatusResponse{}
	// A detail its kind says again, such as how it signs in or as whom, takes the kind's words in its place
	detail := func(name, value string) {
		if value = strings.TrimSpace(value); value == "" {
			return
		}
		if at := slices.IndexFunc(response.Details, func(d *providerv1.Detail) bool { return d.GetName() == name }); at >= 0 {
			response.Details[at].Value = value
			return
		}
		response.Details = append(response.Details, &providerv1.Detail{Name: name, Value: value})
	}
	// Every credential the status reads is read once for it, as it is kept: looking at a provider never renews its sign-in
	look := s.credentials.Look()
	viewed, err := look.View(instance, "", "", s.transports.Factories())
	unready, worded := errors.AsType[*credentials.Unready](err)
	switch {
	case worded && (unready.Stop == credentials.StopWaiting || unready.Stop == credentials.StopBilling):
		// Accounts that wait out a limit or are out of credit are still signed in: the limit stops them, and no new sign-in lifts it
		response.LoggedIn = true
		detail("Signs in with", authWords[cmp.Or(instance.Spec.Auth, provider.AuthNone)])
		detail("Limit", unready.Error())
		if !unready.Frees.IsZero() {
			detail("Frees up", credentials.Resets(unready.Frees))
		}
		// The route of a refused view is the provider's own before any credential, which still says where requests go and in what header
		detail("Address", viewed.Route.Shown())
		if auth := instance.Spec.Auth; auth != provider.AuthAWSSigV4 && auth != provider.AuthNone {
			detail("Key header", keyHeaderWords(viewed.Route.KeyForm()))
		}
	case err != nil:
		response.Error = err.Error()
	default:
		route, found := viewed.Route, sourced(viewed.Account, viewed.Credential)
		account = viewed.Account
		response.LoggedIn = true
		detail("Signs in with", authWords[cmp.Or(signsIn(instance, found), provider.AuthNone)])
		if account.Name != "" {
			detail("Account", account.Provider.AccountTitle(account.Name)+lentOf(instance, account.Provider))
		}
		detail("Source", found.Source)
		detail("Identity", shownIdentity(found))
		if !found.Expires.IsZero() {
			detail("Expires", found.Expires.Local().Format("2006-01-02 15:04"))
		}
		detail("Address", route.Shown())
		// The key of a view is the one kept, or the command that mints one before each request, which a look never runs
		keyed := strings.TrimSpace(route.APIKey) != "" || route.Token != nil
		if keyed && route.Sign == nil {
			detail("Key header", keyHeaderWords(route.KeyForm()))
		}
		// What the provider adds to every request: its kind's variables and its own headers and query, what of them is left out, and the
		// variables of its kind's own hosts its address is not one of
		keyed = keyed || route.Sign != nil
		if additions, failed := instance.Spec.Additional(instance.Settings, route.BaseURL, keyed, route.Sign != nil); failed != nil {
			detail("Headers", failed.Error())
		} else {
			detail("Headers", additions.Shown())
			var query []string
			for _, added := range additions.Query {
				query = append(query, added.Name)
			}
			detail("Query", strings.Join(query, ", "))
			detail("Left out", strings.Join(additions.Refused, " "))
			detail("Not sent", strings.Join(additions.Unsent, " "))
		}
	}
	reportCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if request.GetCheck() && !instance.Disabled {
		reportCtx = credentials.Checking(reportCtx)
	}
	if extra, ok := look.Report(reportCtx, account); ok {
		for _, d := range extra {
			detail(d.Name, d.Value)
		}
	}
	return response, nil
}

// Header a key goes in as the provider's Key header setting names it
func keyHeaderWords(form provider.KeyHeader) string {
	for _, option := range providerconfig.KeyHeaders() {
		if option.Value == string(form) {
			return option.Title
		}
	}
	return string(form)
}

// Moves the key an account reads from a variable into the account itself, the default profile's account for one this provider borrows
func (s *service) KeepKey(ctx context.Context, request *providerv1.KeepKeyRequest) (*providerv1.KeepKeyResponse, error) {
	asked, account, err := s.named(ctx, request.GetProfile(), request.GetProvider(), request.GetAccount())
	if err != nil {
		return nil, err
	}
	variable := account.Fields.WrittenString(providerconfig.KeyEnv)
	if account.Name == "" || variable == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "This account doesn't read its API key from an environment variable, so there is nothing to keep.")
	}
	found, ok := account.Lookup(providerconfig.APIKeyField)
	if !ok || strings.TrimSpace(found.APIKey) == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, variable+" is empty, so there is nothing to keep.")
	}
	cfg := account.Provider.Settings.Config()
	if err := s.providers.KeepKey(cfg, account.Provider.ID, account.Name, strings.TrimSpace(found.APIKey)); err != nil {
		return nil, err
	}
	owner, ok := s.providers.Instance(cfg, account.Provider.ID)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "The profile "+cfg.Profile()+" has no provider named "+account.Provider.ID+".")
	}
	if lentFrom(asked, owner) == "" {
		asked = owner
	}
	return &providerv1.KeepKeyResponse{Account: s.shown(asked, owner, account.Name, s.credentials.Look())}, nil
}

// How a credential of the provider signs in: as it says, otherwise as the provider's kind does, a key on a kind that needs none being an
// API key. Empty for no credential
func signsIn(instance provider.Instance, found credentials.Credential) provider.AuthKind {
	switch {
	case !holds(found):
		return ""
	case found.Origin == credentials.Unneeded:
		return provider.AuthNone
	case found.Auth != "":
		return found.Auth
	case instance.Spec.Auth == provider.AuthNone:
		return provider.AuthAPIKey
	}
	return instance.Spec.Auth
}

// How an account signs in, in words
var authWords = map[provider.AuthKind]string{provider.AuthAPIKey: "API key", provider.AuthOAuth: "Account sign-in",
	provider.AuthNone: "None needed", provider.AuthAWSSigV4: "AWS credentials", provider.AuthGCPOAuth: "Google Cloud credentials"}
