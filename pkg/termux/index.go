package termux

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// Package represents one package stanza in a Termux repository index.
type Package struct {
	Name, Version, Arch string
	Depends, PreDepends [][]Relation
	Provides            []Relation
	// Filename is the archive path under a mirror, with its byte Size and lowercase hex SHA256.
	Filename string
	Size     int64
	SHA256   string
}

// Needs returns PreDepends followed by Depends.
func (p Package) Needs() [][]Relation {
	return append(append([][]Relation{}, p.PreDepends...), p.Depends...)
}

// Index stores packages for one architecture and maps virtual package names to their providers.
type Index struct {
	Arch      string
	Packages  map[string]Package
	providers map[string][]Package
}

// ReadIndex parses a Termux Packages index for arch, retaining the newest version of duplicate package names.
func ReadIndex(r io.Reader, arch string) (*Index, error) {
	stanzas, err := Stanzas(r)
	if err != nil {
		return nil, fmt.Errorf("unreadable Termux package index: %w", err)
	}
	index := &Index{Arch: arch, Packages: map[string]Package{}, providers: map[string][]Package{}}
	for _, s := range stanzas {
		p := Package{Name: s.Field("Package"), Version: s.Field("Version"), Arch: s.Field("Architecture"), Filename: s.Field("Filename"),
			SHA256: strings.ToLower(s.Field("SHA256"))}
		if p.Name == "" || p.Version == "" || p.Filename == "" || len(p.SHA256) != 64 {
			return nil, fmt.Errorf("Termux index entry %q is missing a name, version, filename, or SHA256", p.Name)
		}
		if size := s.Field("Size"); size != "" {
			if p.Size, err = strconv.ParseInt(size, 10, 64); err != nil {
				return nil, fmt.Errorf("Termux index entry %s has invalid size %q", p.Name, size)
			}
		}
		if p.Depends, err = Relations(s.Field("Depends")); err != nil {
			return nil, fmt.Errorf("Termux index has invalid Depends for %s: %w", p.Name, err)
		}
		if p.PreDepends, err = Relations(s.Field("Pre-Depends")); err != nil {
			return nil, fmt.Errorf("Termux index has invalid Pre-Depends for %s: %w", p.Name, err)
		}
		provides, err := Relations(s.Field("Provides"))
		if err != nil {
			return nil, fmt.Errorf("Termux index has invalid Provides for %s: %w", p.Name, err)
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

// Meeting returns packages matching r by direct name or Provides entry, ordered with direct matches first.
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
