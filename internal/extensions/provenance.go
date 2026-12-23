package extensions

import (
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Provenance says where an installed extension came from and whether updates can manage it.
type Provenance struct {
	// Name is the extension's name, the identity it was installed under.
	Name string
	// Where it came from: the catalog entry and repository, the git address, or the folder it was copied from.
	From string
	// Placed in the extensions folder by hand, with no install record, so updates leave it alone.
	Manual bool
	// A git checkout the person cloned into the extensions folder, which updates also leave alone.
	Cloned bool
	// What changed since install, or empty when the files match the install record.
	Changed string
}

// Provenance reports, for every extension installed in cfg's profile, how it got there and whether its files changed since install. It
// reads install records and hashes files, and never contacts a source or writes anything.
func (h *Extensions) Provenance(cfg *config.Config) []Provenance {
	var out []Provenance
	for _, e := range h.Installed(cfg) {
		p := Provenance{Name: e.Name}
		switch e.Record.Source {
		case FromCatalog:
			p.From = "the catalog entry " + e.Record.Entry + " (" + e.Record.URL + ")"
		case FromGit:
			p.From = e.Record.URL
			if e.Record.Subdir != "" {
				p.From += ", folder " + e.Record.Subdir
			}
		case FromFolder:
			p.From = "the folder " + e.Record.URL
		default:
			p.Manual = true
			p.Cloned = fsx.Exists(filepath.Join(e.Dir, ".git"))
			p.From = e.Dir
		}
		if !p.Manual {
			switch now, err := digest(e.Dir); {
			case err != nil:
				p.Changed = "Its files could not be read to compare them with the install record: " + err.Error()
			case e.Record.Digest == "":
				p.Changed = "Its install record has no digest of its files, so changes since install cannot be ruled out."
			case now != e.Record.Digest && !builtHere(e):
				p.Changed = "Its files changed since it was installed, so an update would replace those changes."
			}
		}
		out = append(out, p)
	}
	return out
}
