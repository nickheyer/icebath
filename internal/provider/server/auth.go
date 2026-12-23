package server

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// account builds the Account proto for a listing using cached credential lookup results.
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
		CredentialOrigin: origins()[found.Origin],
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
		KeyCmd:           account.Fields.WrittenString(providerconfig.KeyCmd),
		Fields:           accountFields(instance, account),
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
	message.Place = int32(max(slices.Index(instance.Accounts, name), 0))
	message.SignsIn = accountSignsIn(instance, message)
	message.Actions = accountActions(instance, message)
	message.Trouble = accountTrouble(instance, message)
	return message
}

// accountSignsIn reports whether the account connects by signing in rather than with a key: a browser or cloud sign-in, another
// program's sign-in, or an account with no credential yet on a kind that signs in unless it is given a key.
func accountSignsIn(instance provider.Instance, account *providerv1.Account) bool {
	switch provider.AuthKind(account.GetAuth()) {
	case provider.AuthOAuth, provider.AuthGCPOAuth, provider.AuthAWSSigV4:
		return true
	case "":
		if account.GetProgram() == "" {
			return instance.Spec.SignIn && account.GetKeyEnv() == "" && account.GetKeyCmd() == ""
		}
	}
	return account.GetProgram() != ""
}

// clearable reports whether the account has a limit or failure state that Reset clears.
func clearable(account *providerv1.Account) bool {
	switch account.GetStatus() {
	case credentials.AtLimit, credentials.Gone, credentials.NeedsSignIn:
		return true
	}
	return account.GetResets() != nil
}

// accountActions returns the actions that apply to the account of instance, in the order a client offers them: connecting it again
// the way it connects, renewing a sign-in that refreshes, clearing a limit, rotation and order among several accounts, storing a key
// read from a variable, renaming and removing.
func accountActions(instance provider.Instance, account *providerv1.Account) []providerv1.AccountAction {
	var actions []providerv1.AccountAction
	switch {
	case account.GetSignsIn():
		actions = append(actions, providerv1.AccountAction_ACCOUNT_ACTION_SIGN_IN)
	case instance.Spec.Keyed():
		actions = append(actions, providerv1.AccountAction_ACCOUNT_ACTION_EDIT_KEY)
	}
	if account.GetRenewable() {
		actions = append(actions, providerv1.AccountAction_ACCOUNT_ACTION_RENEW)
	}
	if clearable(account) {
		actions = append(actions, providerv1.AccountAction_ACCOUNT_ACTION_CLEAR_LIMIT)
	}
	if n := len(instance.Accounts); n > 1 {
		actions = append(actions, providerv1.AccountAction_ACCOUNT_ACTION_ROTATION)
		place := slices.Index(instance.Accounts, account.GetName())
		if place > 0 {
			actions = append(actions, providerv1.AccountAction_ACCOUNT_ACTION_MOVE_UP)
		}
		if place >= 0 && place < n-1 {
			actions = append(actions, providerv1.AccountAction_ACCOUNT_ACTION_MOVE_DOWN)
		}
	}
	if account.GetKeyEnv() != "" {
		actions = append(actions, providerv1.AccountAction_ACCOUNT_ACTION_STORE_KEY)
	}
	return append(actions, providerv1.AccountAction_ACCOUNT_ACTION_RENAME, providerv1.AccountAction_ACCOUNT_ACTION_REMOVE)
}

// accountTrouble says what is wrong with the account and what to do next, or nothing when it is fine.
func accountTrouble(instance provider.Instance, account *providerv1.Account) string {
	switch account.GetStatus() {
	case credentials.AtLimit:
		if at := account.GetResets(); at != nil {
			return "Limit reached until " + provider.Clock(at.AsTime()) + "."
		}
		return "Limit reached."
	case credentials.NeedsSignIn:
		return "Sign-in expired. Sign in again."
	case credentials.Gone:
		if account.GetSignsIn() {
			return instance.Label() + " rejected this account. Sign in again."
		}
		return instance.Label() + " rejected this account. Enter a new key."
	case credentials.Unavailable:
		return cmp.Or(account.GetMissing(), "No API key or active sign-in.")
	}
	return ""
}

// standardAccountFields lists account keys mapped to dedicated Account fields or internal sign-in state.
var standardAccountFields = map[string]bool{
	providerconfig.Title:         true,
	providerconfig.APIKeyField:   true,
	providerconfig.InRotation:    true,
	providerconfig.Priority:      true,
	providerconfig.KeyEnv:        true,
	providerconfig.KeyCmd:        true,
	providerconfig.Identity:      true,
	providerconfig.Program:       true,
	providerconfig.SignIn:        true,
	providerconfig.SignInKept:    true,
	providerconfig.SignInExpires: true,
}

// accountFields returns non-secret custom account fields with unexpanded config values.
func accountFields(instance provider.Instance, account credentials.Account) map[string]string {
	written, _ := account.Fields.Written("").(map[string]any)
	if len(written) == 0 {
		return nil
	}
	secrets := map[string]bool{}
	for _, field := range instance.Spec.AccountFields() {
		if field.Secret {
			secrets[field.Key] = true
		}
	}
	var out map[string]string
	for key, raw := range written {
		if raw == nil || standardAccountFields[key] || secrets[key] || credential.Secret(key) {
			continue
		}
		text := strings.TrimSpace(cast.ToString(raw))
		if text == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[key] = text
	}
	return out
}

// shownIdentity returns the credential identity, omitting command outputs that may contain secrets.
func shownIdentity(found credentials.Credential) string {
	if found.Origin == credentials.Command {
		return ""
	}
	return found.Identity
}

// sourced preserves the written ${NAME} reference when found.Source matches the expanded variable name.
func sourced(account credentials.Account, found credentials.Credential) credentials.Credential {
	if linked := strings.TrimSpace(account.Fields.GetString(providerconfig.KeyEnv)); linked != "" && found.Source == linked {
		found.Source = cmp.Or(strings.TrimSpace(account.Fields.WrittenString(providerconfig.KeyEnv)), linked)
	}
	return found
}

// named resolves the provider instance and target account (borrowing from the default profile if needed).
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

// Renew refreshes an account's credentials and clears its cached limits. A request whose request ID an earlier one carried gets that
// one's answer without a second refresh at the provider, and a refresh that began finishes when its caller leaves.
func (s *service) Renew(ctx context.Context, request *providerv1.RenewRequest) (*providerv1.RenewResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())), request.GetAccount())
	return s.renewed.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.RenewResponse, error) {
		asked, account, err := s.named(ctx, request.GetProfile(), request.GetProvider(), request.GetAccount())
		if err != nil {
			return nil, err
		}
		bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := s.credentials.Refresh(bounded, account, true); err != nil {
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
	})
}

// Reset clears cached rate-limit state for one or all accounts of a provider.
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

// RenameAccount renames an account and moves its key. A request whose request ID an earlier one carried gets that one's answer instead
// of finding the account gone from its old key, and a rename that began finishes when its caller leaves.
func (s *service) RenameAccount(ctx context.Context, request *providerv1.RenameAccountRequest) (*providerv1.RenameAccountResponse, error) {
	live, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(live.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())), request.GetAccount())
	return s.retitled.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.RenameAccountResponse, error) {
		asked, owner, cfg, err := s.holder(ctx, request.GetProfile(), request.GetProvider())
		if err != nil {
			return nil, err
		}
		name, err := s.providers.RenameAccount(context.WithoutCancel(ctx), cfg, owner.ID, request.GetAccount(), request.GetName())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		renamed, ok := s.providers.Instance(cfg, owner.ID)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, "Profile "+cfg.Profile()+" has no provider named "+owner.ID+".")
		}
		if lentFrom(asked, renamed) == "" {
			asked = renamed
		}
		return &providerv1.RenameAccountResponse{Account: s.shown(asked, renamed, name, s.credentials.Look())}, nil
	})
}

// Status returns provider readiness, auth details, address, and request additions without refreshing tokens unless Check is true.
func (s *service) Status(ctx context.Context, request *providerv1.StatusRequest) (*providerv1.StatusResponse, error) {
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	account := credentials.Of(instance, "")
	response := &providerv1.StatusResponse{}
	// Overwrite earlier details when a plugin-supplied detail repeats the same label.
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
	// Read credentials once without triggering refreshes.
	look := s.credentials.Look()
	viewed, err := look.View(instance, "", "", s.transports.Factories())
	unready, worded := errors.AsType[*credentials.Unready](err)
	switch {
	case worded && (unready.Stop == credentials.StopWaiting || unready.Stop == credentials.StopBilling):
		// Rate-limited or out-of-credit accounts are still signed in.
		response.LoggedIn = true
		detail("Signs in with", authWords()[cmp.Or(instance.Spec.Auth, provider.AuthNone)])
		detail("Limit", unready.Error())
		if !unready.Frees.IsZero() {
			detail("Frees up", credentials.Resets(unready.Frees))
		}
		// Route on an unready view still contains the provider's base address and key header.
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
		detail("Signs in with", authWords()[cmp.Or(signsIn(instance, found), provider.AuthNone)])
		if account.Name != "" {
			detail("Account", account.Provider.AccountTitle(account.Name)+lentOf(instance, account.Provider))
		}
		detail("Source", found.Source)
		detail("Identity", shownIdentity(found))
		if !found.Expires.IsZero() {
			detail("Expires", found.Expires.Local().Format("2006-01-02 15:04"))
		}
		detail("Address", route.Shown())
		// Keyed if a static key or command-minted token is present.
		keyed := strings.TrimSpace(route.APIKey) != "" || route.Token != nil
		if keyed && route.Sign == nil {
			detail("Key header", keyHeaderWords(route.KeyForm()))
		}
		// Append configured headers, query parameters, and any ignored or unsent variables.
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

// keyHeaderWords returns the display title for a KeyHeader setting value.
func keyHeaderWords(form provider.KeyHeader) string {
	for _, option := range providerconfig.KeyHeaders() {
		if option.Value == string(form) {
			return option.Title
		}
	}
	return string(form)
}

// KeepKey copies an account's environment-variable API key into stored account config. A request whose request ID an earlier one
// carried gets that one's answer instead of finding the account no longer reads its key from a variable.
func (s *service) KeepKey(ctx context.Context, request *providerv1.KeepKeyRequest) (*providerv1.KeepKeyResponse, error) {
	live, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(live.Profile(), strings.ToLower(strings.TrimSpace(request.GetProvider())), request.GetAccount())
	return s.keptKeys.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.KeepKeyResponse, error) {
		asked, account, err := s.named(ctx, request.GetProfile(), request.GetProvider(), request.GetAccount())
		if err != nil {
			return nil, err
		}
		variable := account.Fields.WrittenString(providerconfig.KeyEnv)
		if account.Name == "" || variable == "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "This account does not read its API key from an environment "+
				"variable, so there is nothing to save.")
		}
		found, ok := account.Lookup(providerconfig.APIKeyField)
		if !ok || strings.TrimSpace(found.APIKey) == "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, variable+" is empty, so there is nothing to save.")
		}
		cfg := account.Provider.Settings.Config()
		if err := s.providers.KeepKey(cfg, account.Provider.ID, account.Name, strings.TrimSpace(found.APIKey)); err != nil {
			return nil, err
		}
		owner, ok := s.providers.Instance(cfg, account.Provider.ID)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, "Profile "+cfg.Profile()+" has no provider named "+account.Provider.ID+".")
		}
		if lentFrom(asked, owner) == "" {
			asked = owner
		}
		return &providerv1.KeepKeyResponse{Account: s.shown(asked, owner, account.Name, s.credentials.Look())}, nil
	})
}

// signsIn returns the effective authentication kind for a credential.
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

// authWords maps AuthKind values to display labels.
var authWords = sync.OnceValue(func() map[provider.AuthKind]string {
	return map[provider.AuthKind]string{provider.AuthAPIKey: "API key", provider.AuthOAuth: "Account sign-in",
		provider.AuthNone: "None needed", provider.AuthAWSSigV4: "AWS credentials", provider.AuthGCPOAuth: "Google Cloud credentials"}
})
