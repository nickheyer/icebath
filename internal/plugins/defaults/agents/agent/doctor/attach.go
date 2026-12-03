package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/clipimage"
	"github.com/nickheyer/icebath/v2/pkg/pdfpages"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Checks of what a session attaches with the programs of this computer: images on the clipboard, and the pages of PDFs
type attaching struct {
	// Where commands run, which gives the sudo password an install for the whole computer runs with
	terminal *terminal.Terminal
}

func (a attaching) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "agent.clipboard", Title: "Clipboard images", Area: doctor.AreaTools, Order: 60, Run: a.clipboard},
		{Name: "agent.pdf", Title: "PDF pages", Area: doctor.AreaTools, Order: 61, Run: a.pdfs},
	}
}

// Whether poppler, which renders the pages of a PDF a session attaches as images, is installed: without it the pages go as their text, which
// the repair ends by installing it
func (a attaching) pdfs(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	missing := pdfpages.Lacks(clipimage.Installed)
	if missing == nil {
		return []doctor.Finding{{Status: doctor.Good, Text: "The pages of a PDF can be attached as images"}}, nil
	}
	finding := doctor.Finding{Status: doctor.Warn, Text: "Poppler is missing, so the pages of a PDF are attached as their text alone",
		Detail: strs.And(missing.Programs) + " missing", Fix: missing.Remedy(), Key: "missing"}
	if installer, ok := proc.Installs(missing.Packages); ok {
		finding.Repair = a.installing(cfg, installer)
	}
	return []doctor.Finding{finding}, nil
}

// What keeps this computer from reading the image on its clipboard, which /paste and the paste key attach to a message: a program to
// install, which the repair installs; a computer with no desktop clipboard is told as a fact
func (a attaching) clipboard(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	err := clipimage.Blocker(clipimage.Here(), clipimage.Installed)
	missing, lacks := errors.AsType[*clipimage.Missing](err)
	switch {
	case lacks:
		finding := doctor.Finding{Status: doctor.Warn, Text: missing.Program + " is missing, so images on the clipboard can't be pasted",
			Detail: "package " + missing.Package, Fix: missing.Remedy(), Key: "missing"}
		if installer, ok := proc.Installs(missing.Packages); ok {
			finding.Repair = a.installing(cfg, installer)
		}
		return []doctor.Finding{finding}, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Note, Text: "No desktop clipboard is reachable here, so images are attached by their path",
			Detail: err.Error(), Key: "unreachable"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Images on the clipboard can be pasted"}}, nil
}

// Variables of this process the package manager downloads through besides those of the machine: its proxy
var proxies = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"}

// Installs the package with the package manager of this computer, through sudo where the manager installs for the whole computer: with the
// password Sudo of the settings keeps, else one given before, else one a person types at a terminal of icebath, each checked with sudo
// first, none where sudo asks none; answering what it did
func (a attaching) installing(cfg *config.Config, installer proc.Installer) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		argv, stdin := installer.Args(), ""
		if installer.Root() {
			var err error
			if argv, stdin, err = a.terminal.Sudo(ctx, cfg, append([]string{"sudo"}, argv...)); err != nil {
				return "", fmt.Errorf("%s did not install it. %s Or run `%s` yourself.", installer.Manager, strs.Full(err.Error()),
					installer.Command())
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		helper := proc.Helper(ctx, proxies, argv...)
		helper.Stdin = strings.NewReader(stdin)
		out, err := helper.CombinedOutput()
		if err != nil {
			// A password given before that sudo turned down is forgotten, so the next repair asks again
			a.terminal.SudoRefused(cfg, "", string(out))
			return "", fmt.Errorf("%s did not install it: %s Run `%s` yourself.", installer.Manager,
				strs.Sentence(cmp.Or(strs.Last(string(out)), err.Error())), installer.Command())
		}
		return "Installed " + installer.Package + " with " + installer.Manager + ".", nil
	}
}
