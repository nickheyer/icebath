package app

import (
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
	vaultv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// vaultPages returns searchable subpages for the vault key, local items (excluding secrets), and password managers.
func vaultPages(kit *tui.Kit, service vaultv1connect.VaultServiceClient, name string) []tui.Page {
	key := tui.Page{Title: "Vault key", About: "Vault key storage", Words: "keychain file encryption", Argument: KeyOf,
		Keys: []string{vaultconfig.KeyStorage}}
	return append([]tui.Page{key}, kit.Remembered("vault:"+name, func() []tui.Page { return readPages(kit, service, name) })...)
}

// readPages queries the vault listing to build item and manager search pages, returning nil on error.
func readPages(kit *tui.Kit, service vaultv1connect.VaultServiceClient, name string) []tui.Page {
	listed, err := service.List(kit.Env.Ctx, &vaultv1.ListRequest{Profile: name, Bare: true})
	if err != nil {
		return nil
	}
	pages := []tui.Page{}
	named := kinds()
	for _, item := range listed.GetItems() {
		pages = append(pages, tui.Page{Title: item.GetLabel(), About: withArticle(named[item.GetKind()]), Words: item.GetOrigin() + " " + item.GetIdentifier(),
			Argument: ItemOf + item.GetHandle()})
	}
	for _, source := range listed.GetSources() {
		pages = append(pages, tui.Page{Title: source.GetDisplayName(), About: "A password manager",
			Words: source.GetName() + " password manager accounts logins", Argument: source.GetName(), Keys: []string{managerSection(source.GetName()) + "."}})
	}
	return pages
}
