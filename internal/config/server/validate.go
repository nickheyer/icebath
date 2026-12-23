package server

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/server"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Validate checks a value, typed text or a new entry name the way Set, Put or Rename would take it, and writes nothing. What they would
// refuse is an answer: the sentence they would refuse it with and the error detail type they would attach. Only a request for a profile
// the server does not have, or with nothing to check, is refused.
func (s *service) Validate(ctx context.Context, request *configv1.ValidateRequest) (*configv1.ValidateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	g := s.writes(ctx, cfg, request.GetTag(), request.GetConsented())
	key := request.GetKey()
	var value, shown string
	switch input := request.GetInput().(type) {
	case *configv1.ValidateRequest_Value:
		value, shown, err = g.validValue(key, input.Value)
	case *configv1.ValidateRequest_Text:
		value, shown, err = g.validText(key, input.Text)
	case *configv1.ValidateRequest_Name:
		err = g.validName(key, input.Name, request.GetFrom())
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "Validate needs a value, typed text or an entry name to check.")
	}
	if err != nil {
		return answered(g.l, err)
	}
	return &configv1.ValidateResponse{Value: value, Shown: shown}, nil
}

// answered turns err, the refusal Set, Put or Rename would answer with, into the answer Validate gives in language l, or hands back an
// error that says the check itself could not run.
func answered(l *lang.Language, err error) (*configv1.ValidateResponse, error) {
	refused, ok := err.(*connect.Error)
	if !ok {
		return nil, server.Refuse(connect.CodeInternal, err)
	}
	switch refused.Code() {
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodePermissionDenied, connect.CodeNotFound,
		connect.CodeAlreadyExists, connect.CodeOutOfRange:
	default:
		return nil, err
	}
	problem := refused.Message()
	// The words of the error a refusal wraps are said in the request's language, as a refusal the server answers with is.
	if cause := refused.Unwrap(); cause != nil && strings.Contains(problem, cause.Error()) {
		problem = strings.Replace(problem, cause.Error(), l.Error(cause), 1)
	}
	answer := &configv1.ValidateResponse{Problem: problem}
	for _, detail := range refused.Details() {
		if detail.Type != "" {
			answer.Refusal = detail.Type
			break
		}
	}
	return answer, nil
}

// validValue checks value, single-line YAML, as Set would save it to key, and returns what Set would store and how a settings list
// says it.
func (g *writing) validValue(key, value string) (string, string, error) {
	if g.s.envKey(g.cfg, key) {
		change, err := g.s.envStaged(g.cfg, key, value)
		if err != nil {
			return "", "", err
		}
		return g.envSaid(change)
	}
	_, _, setting := target(g.cfg, key)
	writes, err := g.staged(key, value)
	if err != nil {
		return "", "", err
	}
	return g.dry(key, !setting, writes)
}

// validText checks text as Put would save it to key, and returns what Put would store and how a settings list says it. Blank text for a
// secret, or for a setting that follows another, is valid and stores nothing: a client leaves such a field out to keep what it holds.
func (g *writing) validText(key, text string) (string, string, error) {
	if system := g.cfg.ManagedSystem(); system != "" {
		return "", "", refusal(&config.LockedError{By: config.ByPackageManager, Source: system}, connect.CodePermissionDenied)
	}
	if err := spelling(key); err != nil {
		return "", "", err
	}
	if locked := g.cfg.Lock(key); locked != nil {
		return "", "", refusal(locked, connect.CodePermissionDenied)
	}
	if g.s.envKey(g.cfg, key) {
		change, err := g.s.envChecked(g.cfg, key, text)
		if err != nil {
			return "", "", err
		}
		return g.envSaid(change)
	}
	w, verbatim, ok := target(g.cfg, key)
	if !ok {
		section, isSection := g.cfg.Section(key)
		if !isSection {
			return "", "", g.s.unknown(g.cfg, key, true)
		}
		value, err := typed(config.Setting{Key: section.Key}, false, text)
		if err != nil {
			return "", "", invalid(err)
		}
		sent, mapping := value.(map[string]any)
		if !mapping {
			return "", "", sectionRefusal(g.cfg, section, key)
		}
		writes, err := g.sectionWrites(section.Key, sent)
		if err != nil {
			return "", "", err
		}
		return g.dry(section.Key, true, writes)
	}
	if w.known && strings.TrimSpace(text) == "" && (w.setting.Secret || w.setting.Follows != "") {
		return "", "", nil
	}
	value, err := typed(w.setting, verbatim, text)
	if err != nil {
		return "", "", invalid(err)
	}
	if err := g.prepare(&w, value); err != nil {
		return "", "", err
	}
	return g.dry(key, false, []*write{&w})
}

// validName checks name as the name of a new entry of the table at key, or, with from, as the new name of the entry from, the way Set
// and Rename would take it.
func (g *writing) validName(key, name, from string) error {
	w, _, ok := target(g.cfg, key)
	if !ok {
		return g.s.unknown(g.cfg, key, true)
	}
	reached, err := g.reach(&w)
	if err != nil {
		return err
	}
	if !reached.declared || reached.at.setting.Kind() != config.Table {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s is not a table, so it holds no entries to name.", key))
	}
	table := reached.at
	if from != "" {
		held, _ := g.cfg.Written(table.key).(map[string]any)
		stored, there := entryNamed(held, from, table.setting.Entry != nil && table.setting.Entry.IgnoreCase)
		if !there {
			return connect.NewError(connect.CodeNotFound, fmt.Sprintf(g.l.Copy("refusal:config_entries:missing",
				"%s holds no %s named %s. Nothing was changed."), g.title(table), g.noun(table), from))
		}
		from = stored
		if locked := g.cfg.Lock(table.key + "." + config.Escape(from)); locked != nil {
			return refusal(locked, connect.CodePermissionDenied)
		}
	}
	if err := g.renamable(table, name, from); err != nil {
		return err
	}
	if locked := g.cfg.Lock(table.key + "." + config.Escape(name)); locked != nil {
		return refusal(locked, connect.CodePermissionDenied)
	}
	return nil
}

// dry checks writes as writeAll checks them before it writes anything, the masked copies of keys they would save and the locks, pins and
// guards of every key they change, and returns what they would store, single-line YAML with each secret masked, and how a settings list
// says it. For a section, key, the value is a mapping of what each of its settings would store.
func (g *writing) dry(key string, section bool, writes []*write) (string, string, error) {
	for _, w := range writes {
		if !w.changes {
			continue
		}
		at := w.setting.Key
		if err := credential.Refuse(w.value, func() any { return heldAt(g.cfg, at) }, config.Parts(at), credentialAt(g.cfg, true)); err != nil {
			return "", "", refusal(err, connect.CodeInvalidArgument)
		}
		if err := g.cfg.Plan(w.whole, w.inside, at, w.sent, w.checked, w.located).Refusal(); err != nil {
			return "", "", refusal(err, connect.CodeFailedPrecondition)
		}
	}
	if !section && len(writes) == 1 {
		return g.storedSaid(writes[0])
	}
	whole := map[string]any{}
	prefix := strings.ToLower(key) + "."
	for _, w := range writes {
		stored := w.located
		if !w.changes {
			stored = w.sent
		}
		rest := w.setting.Key
		if strings.HasPrefix(strings.ToLower(rest), prefix) {
			rest = rest[len(prefix):]
		}
		putPath(whole, config.Parts(rest), maskedAt(w, stored))
	}
	value, err := encode(whole)
	if err != nil {
		return "", "", err
	}
	return value, security.Said(config.Setting{Key: key, Default: ""}, value), nil
}

// storedSaid returns what w would store, single-line YAML with each secret masked, and how a settings list says it.
func (g *writing) storedSaid(w *write) (string, string, error) {
	stored := w.located
	if !w.changes {
		stored = w.sent
	}
	hidden := maskedAt(w, stored)
	value, err := encode(hidden)
	if err != nil {
		return "", "", err
	}
	setting := w.setting
	switch {
	case !w.known:
		return value, security.Said(config.Setting{Key: setting.Key, Default: ""}, value), nil
	case setting.Secret:
		text, _ := hidden.(string)
		return value, text, nil
	}
	shown, _ := g.cfg.Showing(setting, stored)
	if config.Equal(stored, setting.DefaultValue()) {
		return value, setting.Say(shown), nil
	}
	return value, security.Said(setting, shown), nil
}

// envSaid returns the value change would save to the .env file, single-line YAML with a secret masked, and how a settings list says it.
func (g *writing) envSaid(change envChange) (string, string, error) {
	shown := change.value
	if change.value != "" && !config.Reference(change.value) && g.s.secretVariable(g.cfg, change.name) {
		shown = config.Hidden
	} else {
		shown = security.Said(config.Setting{Key: change.name, Default: ""}, shown)
	}
	value, err := encode(shown)
	return value, shown, err
}

// maskedAt returns value, what w stores at its key, with each secret it holds masked as a settings list masks it.
func maskedAt(w *write, value any) any {
	if w.inside == "" {
		return config.Masked(w.whole, value)
	}
	parts := config.Parts(w.inside)
	wrapped := value
	for i := len(parts) - 1; i >= 0; i-- {
		wrapped = map[string]any{parts[i]: wrapped}
	}
	hidden := config.Masked(w.whole, wrapped)
	for _, part := range parts {
		held, ok := hidden.(map[string]any)
		if !ok {
			if filled(value) {
				return config.Hidden
			}
			return value
		}
		hidden = held[part]
	}
	return hidden
}

// putPath puts value into whole at the path parts names, making the mappings on the way.
func putPath(whole map[string]any, parts []string, value any) {
	for i, part := range parts {
		if i == len(parts)-1 {
			whole[part] = value
			return
		}
		next, ok := whole[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			whole[part] = next
		}
		whole = next
	}
}
