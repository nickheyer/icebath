package termux

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Files describes a package archive's libraries in lib/ and its ELF objects by prefix-relative path (such as bin/python3.14).
type Files struct {
	Libraries []string
	Objects   map[string]Object
}

// Opener reads and SHA-256-verifies a package archive for closure resolution.
type Opener func(p Package) (Files, error)

// Plan describes the closure of a Termux program on a device, including packages to fetch and external dependencies.
type Plan struct {
	Arch string
	// Take lists the root package first, followed by dependency packages in discovery order.
	Take []Package
	// For maps each non-root package name to the libraries that caused it to be included.
	For map[string][]string
	// System lists Android system libraries required by taken packages.
	System []string
	// Linked maps required library filenames found on the device to their owning package (or "" if unowned).
	Linked map[string]string
	// Wanted lists packages from Taken Depends that are missing on the device and supply no needed libraries.
	// Users must install them separately because binaries inside icebath's directory cannot resolve them.
	Wanted []string
	// Stranded maps package names to ELF paths that require non-Android libraries without an RPATH/RUNPATH.
	Stranded map[string][]string
	// Foreign maps package names to ELF paths built for another CPU architecture.
	Foreign map[string][]string
}

// Refusal explains why a package closure could not be built and optionally gives the Termux install command.
type Refusal struct {
	Reason  string
	Install string
}

func (r *Refusal) Error() string {
	if r.Install == "" {
		return r.Reason
	}
	return r.Reason + " Install Termux's build with " + r.Install + "."
}

// Close computes the library and dependency closure for root on device using index, contents, and open.
// It resolves Depends and Pre-Depends through the repository, then walks each archive's ELF dependencies across taken packages,
// Android system libraries, up-to-date device libraries, and packages found via contents.
func Close(index *Index, contents Contents, device Device, root string, open Opener) (*Plan, error) {
	machine, ok := Machine(index.Arch)
	if !ok {
		return nil, &Refusal{Reason: fmt.Sprintf("Termux does not support %s processors.", index.Arch)}
	}
	install := Install(root)
	found := index.Meeting(Relation{Name: root})
	if len(found) == 0 {
		return nil, &Refusal{Reason: fmt.Sprintf("Termux's repository is missing package %s for %s.", root, index.Arch)}
	}
	first := found[0]
	reached := reach(index, device, first)
	plan := &Plan{Arch: index.Arch, Take: []Package{first}, For: map[string][]string{}, Linked: map[string]string{},
		Stranded: map[string][]string{}, Foreign: map[string][]string{}}
	taken := map[string]bool{first.Name: true}
	// provided tracks libraries from opened archives; coming tracks pending libraries by providing package.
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
				return nil, &Refusal{Reason: fmt.Sprintf("Termux's contents index lists %s in %s, but its archive omits it.", name, by),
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
							return nil, &Refusal{Reason: fmt.Sprintf("%s in %s requires library %s outside Termux's lib directory.", path,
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
					// Prefer a library provided by a reachable dependency (such as libandroid.so from libandroid-stub)
					// over Android's system library, matching Termux's lib-first lookup order.
					q, ok := shipping(index, contents, reached, name, true)
					if !ok && !android {
						q, ok = shipping(index, contents, reached, name, false)
					}
					switch {
					case ok && done[q.Name]:
						return nil, &Refusal{Reason: fmt.Sprintf("Termux's contents index lists %s in %s, but its archive omits it.", name, q.Name),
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
						return nil, &Refusal{Reason: fmt.Sprintf("Library %s required by %s in %s is missing from Termux's "+
							"%s repository and from this device.", name, path, p.Name, index.Arch), Install: install}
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

// reach returns package names reachable from first via unmet Depends/Pre-Depends in BFS order.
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

// meets reports whether device has an installed package satisfying any relation in group.
func meets(device Device, group []Relation) bool {
	for _, r := range group {
		if version, ok := device.Installed[r.Name]; ok && r.Takes(version) {
			return true
		}
	}
	return false
}

// shipping finds a repository package providing library via contents, preferring packages in reached unless reachedOnly is false.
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

// depends computes packages required by take's Depends/Pre-Depends that are neither taken nor installed on device.
// It returns a Refusal if a taken package fails a version constraint or no package satisfies a dependency group.
func depends(index *Index, device Device, take []Package, taken map[string]bool) ([]string, error) {
	var wanted []string
	for _, p := range take {
		for _, group := range p.Needs() {
			if meets(device, group) || metByTaken(index, group, taken) {
				continue
			}
			for _, r := range group {
				if q, ok := index.Packages[r.Name]; ok && taken[r.Name] && !r.Takes(q.Version) {
					return nil, &Refusal{Reason: fmt.Sprintf("%s requires %s, but Termux's repository has %s %s.", p.Name, r, q.Name, q.Version),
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
				return nil, &Refusal{Reason: fmt.Sprintf("%s requires %s, which is missing from Termux's repository and this device.", p.Name,
					Either(group)), Install: Install(take[0].Name)}
			}
			if !slices.Contains(wanted, chosen) {
				wanted = append(wanted, chosen)
			}
		}
	}
	return wanted, nil
}

// metByTaken reports whether any taken package satisfies a relation in group.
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
