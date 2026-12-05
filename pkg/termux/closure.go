package termux

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// One archive of the repository as a closure reads it: the files it puts directly into the prefix's lib folder, and each of its ELF files
// by its path under the prefix, such as bin/python3.14
type Files struct {
	Libraries []string
	Objects   map[string]Object
}

// Reads the archive of a package of the repository, fetched and checked by its SHA-256, for a closure
type Opener func(p Package) (Files, error)

// The closure of a program on a phone: what is taken from the repository, and what it finds elsewhere
type Plan struct {
	Arch string
	// The program's package first, then every package taken with it, in the order the closure reached them
	Take []Package
	// Libraries of each package past the first that something taken needs, which is why it is taken
	For map[string][]string
	// Libraries Android gives apps that something taken needs
	System []string
	// Libraries something taken needs that the phone's Termux has from a current package, by file name, with the package owning each (empty
	// for a file no package owns)
	Linked map[string]string
	// Wanted lists packages from the taken packages' Depends fields that the phone's Termux lacks and that do not supply any library the
	// taken packages need. A user installs them. They are never taken, because nothing in icebath's folder would read them.
	Wanted []string
	// Stranded lists the taken packages' ELF files, by package, that need libraries besides Android's but do not set a library search
	// folder, so they run from icebath's folder only when their libraries are already loaded.
	Stranded map[string][]string
	// ELF files of the packages taken built for another processor, by package, which nothing here loads
	Foreign map[string][]string
}

// Why a closure can't be had, in words, and the line a user types in Termux to install its own build instead, empty when that would not
// help either
type Refusal struct {
	Reason  string
	Install string
}

func (r *Refusal) Error() string {
	if r.Install == "" {
		return r.Reason
	}
	return r.Reason + " Termux's own build installs with " + r.Install + "."
}

// The closure of the program a package of the repository holds, on a phone as the device describes it. The package's Depends and
// Pre-Depends are followed to their end first, through the repository where the phone lacks what they name (alternatives: the first the
// phone has, otherwise the first the repository has. Virtual names through Provides. Every version relation honoured. A cycle ended where
// it closes). Then each archive taken is read through open, and every library its ELF files need is found, in order: in an archive taken;
// among Android's. In the phone's Termux, from a package installed at the repository's version or newer, or from a file no package owns;
// otherwise in the package of the repository that ships it by the contents index, one the Depends reach first, which is taken and read in
// turn, until nothing new is needed
func Close(index *Index, contents Contents, device Device, root string, open Opener) (*Plan, error) {
	machine, ok := Machine(index.Arch)
	if !ok {
		return nil, &Refusal{Reason: fmt.Sprintf("Termux builds nothing for %s processors.", index.Arch)}
	}
	install := Install(root)
	found := index.Meeting(Relation{Name: root})
	if len(found) == 0 {
		return nil, &Refusal{Reason: fmt.Sprintf("Termux's repository has no package %s for %s.", root, index.Arch)}
	}
	first := found[0]
	reached := reach(index, device, first)
	plan := &Plan{Arch: index.Arch, Take: []Package{first}, For: map[string][]string{}, Linked: map[string]string{},
		Stranded: map[string][]string{}, Foreign: map[string][]string{}}
	taken := map[string]bool{first.Name: true}
	// Libraries the archives read ship, and those a package taken but not read yet is to ship, with that package. The packages read
	provided, coming, done := map[string]bool{}, map[string]string{}, map[string]bool{}
	system := map[string]bool{}
	current := func(owner string) bool {
		if owner == "" {
			return true
		}
		installed, ok := device.Installed[owner]
		if !ok {
			return false
		}
		p, ok := index.Packages[owner]
		return !ok || Compare(installed, p.Version) >= 0
	}
	queue := []Package{first}
	for len(queue) > 0 {
		read := map[string]Files{}
		for _, p := range queue {
			files, err := open(p)
			if err != nil {
				return nil, err
			}
			read[p.Name], done[p.Name] = files, true
			for _, name := range files.Libraries {
				provided[name] = true
			}
		}
		for name, by := range coming {
			if _, now := read[by]; now && !provided[name] {
				return nil, &Refusal{Reason: fmt.Sprintf("Termux's contents index says %s ships %s, and its archive does not.", by, name),
					Install: install}
			}
		}
		opened := queue
		queue = nil
		for _, p := range opened {
			files := read[p.Name]
			for _, path := range slices.Sorted(maps.Keys(files.Objects)) {
				o := files.Objects[path]
				if o.Machine != machine {
					plan.Foreign[p.Name] = append(plan.Foreign[p.Name], path)
					continue
				}
				outside := false
				for _, need := range o.Needed {
					name := need
					if strings.Contains(need, "/") {
						rest, under := strings.CutPrefix(need, Prefix+"/lib/")
						if !under || strings.Contains(rest, "/") {
							return nil, &Refusal{Reason: fmt.Sprintf("%s of %s needs the library %s by a path outside Termux's lib folder.", path,
								p.Name, need), Install: install}
						}
						name = rest
					}
					owner, present := device.Libraries[name]
					android := device.System[name] && name == need
					if provided[name] || coming[name] != "" {
						outside = true
						continue
					}
					if present && current(owner) {
						plan.Linked[name] = owner
						outside = true
						continue
					}
					// A library of Android's name that a package the Depends reach ships, such as libandroid.so of libandroid-stub, is that
					// package's, as Termux's own build finds it in Termux's lib folder before Android's
					q, ok := shipping(index, contents, reached, name, true)
					if !ok && !android {
						q, ok = shipping(index, contents, reached, name, false)
					}
					switch {
					case ok && done[q.Name]:
						return nil, &Refusal{Reason: fmt.Sprintf("Termux's contents index says %s ships %s, and its archive does not.", q.Name, name),
							Install: install}
					case ok:
						if !taken[q.Name] {
							taken[q.Name] = true
							plan.Take = append(plan.Take, q)
							queue = append(queue, q)
						}
						coming[name] = q.Name
						if !slices.Contains(plan.For[q.Name], name) {
							plan.For[q.Name] = append(plan.For[q.Name], name)
						}
						outside = true
					case android:
						system[name] = true
					case present:
						plan.Linked[name] = owner
						outside = true
					default:
						return nil, &Refusal{Reason: fmt.Sprintf("The library %s, needed by %s in %s, is not in any package in Termux's "+
							"repository for %s, and this phone's Termux does not have it.", name, path, p.Name, index.Arch), Install: install}
					}
				}
				if outside && len(o.Runpath) == 0 {
					plan.Stranded[p.Name] = append(plan.Stranded[p.Name], path)
				}
			}
		}
	}
	plan.System = slices.Sorted(maps.Keys(system))
	wanted, err := depends(index, device, plan.Take, taken)
	if err != nil {
		return nil, err
	}
	plan.Wanted = wanted
	return plan, nil
}

// Names of the packages the Depends of first reach, first included, in the order they are reached: every group the phone does not meet
// followed through the first package of the repository that meets it, each package once
func reach(index *Index, device Device, first Package) []string {
	seen := map[string]bool{first.Name: true}
	order := []string{first.Name}
	queue := []Package{first}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, group := range p.Needs() {
			if meets(device, group) {
				continue
			}
			for _, r := range group {
				if found := index.Meeting(r); len(found) > 0 {
					if q := found[0]; !seen[q.Name] {
						seen[q.Name] = true
						order = append(order, q.Name)
						queue = append(queue, q)
					}
					break
				}
			}
		}
	}
	return order
}

// Whether the phone's Termux has a package of the group at a version its relation takes
func meets(device Device, group []Relation) bool {
	for _, r := range group {
		if version, ok := device.Installed[r.Name]; ok && r.Takes(version) {
			return true
		}
	}
	return false
}

// Package of the repository that ships a library by the contents index: the first the Depends reach, otherwise, unless only those are asked
// for, the first by name
func shipping(index *Index, contents Contents, reached []string, library string, reachedOnly bool) (Package, bool) {
	var candidates []string
	for _, name := range contents[library] {
		if _, ok := index.Packages[name]; ok {
			candidates = append(candidates, name)
		}
	}
	for _, name := range reached {
		if slices.Contains(candidates, name) {
			return index.Packages[name], true
		}
	}
	if reachedOnly || len(candidates) == 0 {
		return Package{}, false
	}
	slices.Sort(candidates)
	return index.Packages[candidates[0]], true
}

// What the Depends of the packages taken ask that is neither taken nor on the phone: the package of the repository a user installs for
// each such group, in order. A group a package taken meets at another version than its relation takes, or that nothing meets, refuses
// the closure
func depends(index *Index, device Device, take []Package, taken map[string]bool) ([]string, error) {
	var wanted []string
	for _, p := range take {
		for _, group := range p.Needs() {
			if meets(device, group) || metByTaken(index, group, taken) {
				continue
			}
			for _, r := range group {
				if q, ok := index.Packages[r.Name]; ok && taken[r.Name] && !r.Takes(q.Version) {
					return nil, &Refusal{Reason: fmt.Sprintf("%s needs %s, and Termux's repository has %s %s.", p.Name, r, q.Name, q.Version),
						Install: Install(take[0].Name)}
				}
			}
			chosen := ""
			for _, r := range group {
				if found := index.Meeting(r); len(found) > 0 {
					chosen = found[0].Name
					break
				}
			}
			if chosen == "" {
				return nil, &Refusal{Reason: fmt.Sprintf("%s needs %s, which neither Termux's repository nor this phone's Termux has.", p.Name,
					Either(group)), Install: Install(take[0].Name)}
			}
			if !slices.Contains(wanted, chosen) {
				wanted = append(wanted, chosen)
			}
		}
	}
	return wanted, nil
}

// Whether a package taken meets one relation of the group
func metByTaken(index *Index, group []Relation, taken map[string]bool) bool {
	for _, r := range group {
		for _, q := range index.Meeting(r) {
			if taken[q.Name] {
				return true
			}
		}
	}
	return false
}
