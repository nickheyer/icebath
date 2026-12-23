package doctor

import (
	"context"
	"net/http"
	"strconv"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/generate"
)

type checks struct{}

// Register adds the live FAL key check to host.
func Register(host *doctor.Registry) {
	host.Register(checks{})
}

// Checks returns the FAL live key check.
func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "fal.key", Title: "FAL key", Area: doctor.AreaTools, Order: 62, Reach: doctor.Live, Run: key}}
}

// key checks the configured FAL key with an authenticated pricing request without spending generation credit. It returns nothing when no key is set.
func key(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	code, configured, err := generate.CheckKey(ctx, cfg)
	switch {
	case !configured:
		return nil, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Could not reach FAL", Detail: doctor.Said(err), Key: "unreachable",
			Fix: "Check this computer's network connection and proxy settings, then run the live checks again."}}, nil
	case code >= 200 && code < 300:
		return []doctor.Finding{{Status: doctor.Good, Text: "FAL accepted the key"}}, nil
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return []doctor.Finding{{Status: doctor.Fail, Text: "FAL rejected the key", Detail: "HTTP " + strconv.Itoa(code), Key: "rejected",
			Fix: "Check the FAL key, or its Key ID and Key secret, under FAL in /images or /videos."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Could not verify the FAL key", Detail: "HTTP " + strconv.Itoa(code) + " from FAL",
		Key: "unverified"}}, nil
}
