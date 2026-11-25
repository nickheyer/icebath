package termux

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// One package of the repository's index of an architecture
type Package struct {
	Name, Version, Arch string
	Depends, PreDepends [][]Relation
	Provides            []Relation
	// Path of its archive under a mirror, its size and its SHA-256 in lower case hex
	Filename string
	Size     int64
	SHA256   string
}

// What must be there before it: its Pre-Depends, then its Depends
func (p Package) Needs() [][]Relation {
	return append(append([][]Relation{}, p.PreDepends...), p.Depends...)
}

// The repository's packages of one architecture, and the packages that provide each virtual name
type Index struct {
	Arch      string
	Packages  map[string]Package
	providers map[string][]Package
}

// Packages of an index file of the repository (the Packages of one architecture), the newest of a name kept when it lists several; a
// stanza without its name, version, archive or SHA-256 is refused, as apt could not fetch it
func ReadIndex(r io.Reader, arch string) (*Index, error) {
	stanzas, err := Stanzas(r)
	if err != nil {
		return nil, fmt.Errorf("Termux's index of packages does not read: %w", err)
	}
	index := &Index{Arch: arch, Packages: map[string]Package{}, providers: map[string][]Package{}}
	for _, s := range stanzas {
		p := Package{Name: s.Field("Package"), Version: s.Field("Version"), Arch: s.Field("Architecture"), Filename: s.Field("Filename"),
			SHA256: strings.ToLower(s.Field("SHA256"))}
		if p.Name == "" || p.Version == "" || p.Filename == "" || len(p.SHA256) != 64 {
			return nil, fmt.Errorf("Termux's index of packages has an entry without its name, version, archive or SHA-256 (%s).", p.Name)
		}
		if size := s.Field("Size"); size != "" {
			if p.Size, err = strconv.ParseInt(size, 10, 64); err != nil {
				return nil, fmt.Errorf("Termux's index gives %s the size %q.", p.Name, size)
			}
		}
		if p.Depends, err = Relations(s.Field("Depends")); err != nil {
			return nil, fmt.Errorf("Termux's index lists what %s depends on in a way that does not read: %w", p.Name, err)
		}
		if p.PreDepends, err = Relations(s.Field("Pre-Depends")); err != nil {
			return nil, fmt.Errorf("Termux's index lists what %s depends on in a way that does not read: %w", p.Name, err)
		}
		provides, err := Relations(s.Field("Provides"))
		if err != nil {
			return nil, fmt.Errorf("Termux's index lists what %s provides in a way that does not read: %w", p.Name, err)
		}
		for _, group := range provides {
			p.Provides = append(p.Provides, group...)
		}
		if old, ok := index.Packages[p.Name]; ok && Compare(old.Version, p.Version) >= 0 {
			continue
		}
		index.Packages[p.Name] = p
	}
	for _, p := range index.Packages {
		for _, provided := range p.Provides {
			index.providers[provided.Name] = append(index.providers[provided.Name], p)
		}
	}
	for name := range index.providers {
		slices.SortFunc(index.providers[name], func(a, b Package) int { return strings.Compare(a.Name, b.Name) })
	}
	return index, nil
}

// Packages of the index that meet a relation: the package of its name at a version it takes, then those providing it at a version it takes
// (one providing it without a version meets a relation that asks for none), by name
func (x *Index) Meeting(r Relation) []Package {
	var out []Package
	if p, ok := x.Packages[r.Name]; ok && r.Takes(p.Version) {
		out = append(out, p)
	}
	for _, p := range x.providers[r.Name] {
		for _, provided := range p.Provides {
			if provided.Name != r.Name {
				continue
			}
			if r.Op == "" || provided.Op == "=" && r.Takes(provided.Version) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}
