package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Verbs are what /settings shares with ConfigService: the search of a profile's settings, the check of its settings files and where
// those files are.
type Verbs struct {
	s *service
}

// Find returns the sections and settings of cfg's profile that hold every word of query, ranked as ConfigService.Find ranks them, in
// language l.
func (v *Verbs) Find(l *lang.Language, cfg *config.Config, query string) ([]*configv1.Hit, error) {
	return v.s.find(l, cfg.Reading(), query)
}

// Check reports what ConfigService.Check reports for cfg's profile: the variables its settings read, the settings that are inactive or
// stray, and the settings files that do not parse.
func (v *Verbs) Check(ctx context.Context, cfg *config.Config) (*configv1.CheckResponse, error) {
	return v.s.Check(ctx, &configv1.CheckRequest{Profile: cfg.Profile()})
}

// Files reports what ConfigService.Files reports for cfg's profile: the paths of its settings files and its keys file, whether each
// exists, and what an administrator or a package manager manages.
func (v *Verbs) Files(ctx context.Context, cfg *config.Config) (*configv1.FilesResponse, error) {
	return v.s.Files(ctx, &configv1.FilesRequest{Profile: cfg.Profile()})
}

// Beside returns the keys of the settings the picker of setting sets together with its value (Picker.beside), and the key of the
// setting whose picker sets setting with its own (Setting.covered_by), or empty.
func (v *Verbs) Beside(cfg *config.Config, setting config.Setting) (beside []string, coveredBy string) {
	cfg = cfg.Reading()
	return v.s.beside(setting), v.s.coverer(cfg, setting.Key, config.Setting{}, "")
}
