package app

import (
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
	vaultv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// vaultPages returns the pages inside Autofill vault that a Settings search finds: the vault key page, a page for each item in the
// profile's own vault, found by its label, site and identifier but never by its secret, and a page for each password manager that shows
// its settings. Reading the vault may wait on the keychain, so the item and manager pages come from tui.Remembered, which returns the
// pages from the previous read at once and reads them again in the background
func vaultPages(kit *tui.Kit, service vaultv1connect.VaultServiceClient, name string) []tui.Page {
	key := tui.Page{Title: "Vault key", About: "Where the vault key is kept", Words: "keychain file encryption", Argument: KeyOf,
		Keys: []string{vaultconfig.KeyStorage}}
	return append([]tui.Page{key}, tui.Remembered("vault:"+name, func() []tui.Page { return readPages(kit, service, name) })...)
}

// readPages lists the vault for the profile and returns a page for each item and each password manager in the listing. It returns nil when
// the vault cannot be listed, so tui.Remembered keeps the pages from the previous read
func readPages(kit *tui.Kit, service vaultv1connect.VaultServiceClient, name string) []tui.Page {
	listed, err := service.List(kit.Env.Ctx, &vaultv1.ListRequest{Profile: name, Bare: true})
	if err != nil {
		return nil
	}
	pages := []tui.Page{}
	for _, item := range listed.GetItems() {
		pages = append(pages, tui.Page{Title: item.GetLabel(), About: withArticle(kinds[item.GetKind()]), Words: item.GetOrigin() + " " + item.GetIdentifier(),
			Argument: ItemOf + item.GetHandle()})
	}
	for _, source := range listed.GetSources() {
		pages = append(pages, tui.Page{Title: source.GetDisplayName(), About: "A password manager",
			Words: source.GetName() + " password manager accounts logins", Argument: source.GetName(), Keys: []string{managerSection(source.GetName()) + "."}})
	}
	return pages
}
