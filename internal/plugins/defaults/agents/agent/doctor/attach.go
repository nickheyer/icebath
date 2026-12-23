package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/clipimage"
	"github.com/lotekrelay/icebath/v2/pkg/pdfpages"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// attaching checks host tools required for attaching the clipboard image and rendering PDF pages.
type attaching struct {
	// terminal executes commands and provides sudo credentials when package installs require root.
	terminal *terminal.Terminal
}

func (a attaching) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "agent.clipboard", Title: "Clipboard images", Area: doctor.AreaTools, Order: 60, Run: a.clipboard},
		{Name: "agent.pdf", Title: "PDF pages", Area: doctor.AreaTools, Order: 61, Run: a.pdfs},
	}
}

// pdfs checks whether poppler is installed so PDF pages can be attached as rendered images instead of plain text.
func (a attaching) pdfs(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	missing := pdfpages.Lacks(clipimage.Installed)
	if missing == nil {
		return []doctor.Finding{{Status: doctor.Good, Text: "PDF pages can be attached as images"}}, nil
	}
	finding := doctor.Finding{Status: doctor.Warn, Text: "Poppler is missing, so PDF pages are attached as text only",
		Detail: strs.And(missing.Programs) + " missing", Fix: missing.Remedy(), Key: "missing"}
	if installer, ok := proc.Installs(missing.Packages); ok {
		finding.Repair = a.installing(cfg, installer)
	}
	return []doctor.Finding{finding}, nil
}

// clipboard checks whether the server's desktop clipboard and an image-reading tool are available for attaching the clipboard image.
func (a attaching) clipboard(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	err := clipimage.Blocker(clipimage.Here(), clipimage.Installed)
	missing, lacks := errors.AsType[*clipimage.Missing](err)
	switch {
	case lacks:
		finding := doctor.Finding{Status: doctor.Warn,
			Text:   missing.Program + " is missing, so images on the server's clipboard can't be attached",
			Detail: "package " + missing.Package, Fix: missing.Remedy(), Key: "missing"}
		if installer, ok := proc.Installs(missing.Packages); ok {
			finding.Repair = a.installing(cfg, installer)
		}
		return []doctor.Finding{finding}, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Note,
			Text:   "No desktop clipboard is reachable on the server, so attach images by file path or send their bytes",
			Detail: err.Error(), Key: "unreachable"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Images on the server's clipboard can be attached"}}, nil
}

// proxies lists proxy environment variables forwarded to package-manager commands.
var proxies = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"}

// installing returns a repair callback that installs the missing package, prompting for sudo if required.
func (a attaching) installing(cfg *config.Config, installer proc.Installer) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		argv, stdin := installer.Args(), ""
		if installer.Root() {
			var err error
			if argv, stdin, err = a.terminal.Sudo(ctx, cfg, append([]string{"sudo"}, argv...)); err != nil {
				return "", fmt.Errorf("%s failed to install it. %s Or run `%s` manually.", installer.Manager, strs.Full(err.Error()),
					installer.Command())
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		helper := proc.Helper(ctx, proxies, argv...)
		helper.Stdin = strings.NewReader(stdin)
		out, err := helper.CombinedOutput()
		if err != nil {
			// Forget a rejected sudo password so the next repair prompts again.
			a.terminal.SudoRefused(cfg, "", string(out))
			return "", fmt.Errorf("%s failed to install it: %s Run `%s` manually.", installer.Manager,
				strs.Sentence(cmp.Or(strs.Last(string(out)), err.Error())), installer.Command())
		}
		return "Installed " + installer.Package + " with " + installer.Manager + ".", nil
	}
}
