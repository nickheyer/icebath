package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Pickers lists the 1Password accounts the op program on the server's computer knows.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: onepasswordconfig.Accounts, Custom: true, Search: true, Local: true, Choices: s.pickAccounts}}
}

// pickAccounts lists each account by its sign-in address. A client that may not read them, a missing op program and a failed listing
// each leave the reason in the note, and the person types an account.
func (s *service) pickAccounts(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	listed, err := s.Accounts(ctx, &onepasswordv1.AccountsRequest{Profile: cfg.Profile()})
	switch {
	case err != nil:
		result.Note = err.Error()
	case listed.GetBinaryMissing():
		result.Note = "The 1Password op program is not installed. " + listed.GetRemedy()
	default:
		result.Note = strs.Filled(listed.GetError(), listed.GetRemedy())
	}
	for _, account := range listed.GetAccounts() {
		result.Options = append(result.Options, config.PickerOption{Value: account.GetAddress(), Title: account.GetAddress(),
			About: account.GetEmail(), Group: "1Password accounts"})
	}
	return result, nil
}
