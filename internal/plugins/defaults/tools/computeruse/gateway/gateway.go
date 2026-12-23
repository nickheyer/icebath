package gateway

import (
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// capture matches the file name of a shareable capture screenshot: the prefix, 32 hexadecimal digits and a png or jpeg extension.
var capture = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^` + regexp.QuoteMeta(cuconfig.CapturePrefix) + `[0-9a-f]{32}\.(?:png|jpe?g)$`)
})

// mender tells the gateway where capture screenshots really are when a reply names one under a path the model mangled.
type mender struct{}

// Register adds the capture mender to the gateway registry.
func Register(registry *gateway.Registry) {
	registry.Register(mender{})
}

// Platforms returns nil because computer use provides no chat app.
func (mender) Platforms(*config.Config) []gateway.Platform { return nil }

// Mend returns the real path of a capture screenshot named under a mangled path (a Windows path written back as a POSIX one, a wrong
// home folder), matched by its file name, or "" when named is not a capture of this profile. A capture name carries 128 random bits,
// so a model can only write one it was shown.
func (mender) Mend(cfg *config.Config, named string) string {
	trimmed := strings.Trim(strings.TrimSpace(named), "`\"'")
	base := trimmed[strings.LastIndexAny(trimmed, `/\`)+1:]
	if !capture().MatchString(base) {
		return ""
	}
	real := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(cuconfig.CaptureDir), strings.ToLower(base))
	if !fsx.IsFile(real) {
		return ""
	}
	return real
}
