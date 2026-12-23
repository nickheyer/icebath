package secrets

import (
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Region IDs.
const (
	US  = "us"
	EU  = "eu"
	Own = "own"
)

// Server URLs of the Bitwarden clouds. bws uses USServer when no server is set.
const (
	USServer = "https://vault.bitwarden.com"
	EUServer = "https://vault.bitwarden.eu"
)

// Region is a Bitwarden region a client offers when it sets Bitwarden up.
type Region struct {
	// ID is us, eu or own
	ID string
	// Title is the region name and Detail the host of the region or what a self-hosted server is
	Title, Detail string
	// URL is the server URL saved for the region, empty for the US cloud and for a self-hosted server, whose URL the person enters
	URL string
}

// Regions returns the regions a client offers: the US cloud, the EU cloud and a self-hosted server.
func Regions() []Region {
	return []Region{
		{ID: US, Title: "US cloud", Detail: "vault.bitwarden.com"},
		{ID: EU, Title: "EU cloud", Detail: "vault.bitwarden.eu", URL: EUServer},
		{ID: Own, Title: "Self-hosted", Detail: "A Bitwarden server you run"},
	}
}

// RegionOf returns the ID of the region of the server bws reaches at server: us when it is empty or the US cloud, eu for the EU cloud,
// and own for any other server.
func RegionOf(server string) string {
	switch strings.ToLower(Address(server)) {
	case "", USServer:
		return US
	case EUServer:
		return EU
	}
	return Own
}

// TitleOf returns the name of the region with ID id, or id when no region has it.
func TitleOf(id string) string {
	for _, region := range Regions() {
		if region.ID == id {
			return region.Title
		}
	}
	return id
}

// Address returns server trimmed of spaces and of trailing slashes, the form a server URL is saved in.
func Address(server string) string {
	return strings.TrimRight(strings.TrimSpace(server), "/")
}

// CheckAddress refuses a server URL that neither starts with https:// or http:// nor is a ${NAME} reference, since bws cannot reach a
// server without a scheme. An empty URL is the US cloud.
func CheckAddress(server string) error {
	server = Address(server)
	lowered := strings.ToLower(server)
	if server == "" || strings.HasPrefix(lowered, "https://") || strings.HasPrefix(lowered, "http://") || config.Referencing(server) {
		return nil
	}
	return errors.New("Server URL must start with https:// or http://, or be a ${NAME} reference.")
}
