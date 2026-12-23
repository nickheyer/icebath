package profile

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// unsettledActs returns finished renames and deletes whose feature cleanup has not completed, naming name as the profile or as a
// rename's new name.
func (p *Profiles) unsettledActs(name string) []act {
	j, err := fsx.ReadJSON[journal](p.journalPath())
	if err != nil {
		return nil
	}
	var out []act
	for _, a := range j.Acts {
		if a.State != actDone || a.Settled || a.Kind != actRename && a.Kind != actDelete {
			continue
		}
		if a.Profile == name || a.Kind == actRename && a.To == name {
			out = append(out, a)
		}
	}
	return out
}

// Unsettled describes unfinished delete or rename cleanup recorded for name, one sentence each.
func (p *Profiles) Unsettled(name string) []string {
	var out []string
	for _, a := range p.unsettledActs(name) {
		if a.Kind == actRename {
			out = append(out, fmt.Sprintf("Moving saved data from %s to %s did not finish.", a.Profile, a.To))
		} else {
			out = append(out, fmt.Sprintf("Removing saved data of the deleted profile %s did not finish.", a.Profile))
		}
	}
	return out
}

// Resettled reports the outcome of running unfinished cleanup again.
type Resettled struct {
	Done, Failed []string
	// True when no unfinished cleanup was recorded for the name.
	Nothing bool
}

// Settle runs unfinished delete or rename cleanup for name again: the session, chat app and feature data a delete removes or a rename
// moves. Each retry runs under the cross-process profile lock with the profile's work stopped, as the delete or rename did, so nothing
// writes the data while it moves and no other icebath process creates or changes the profile meanwhile. A delete is retried only while no
// profile of that name exists again, so it never removes a newer profile's data.
func (p *Profiles) Settle(name string, by Asking) (Resettled, error) {
	canon, err := Canon(name)
	if err != nil {
		return Resettled{}, err
	}
	pending := p.unsettledActs(canon)
	if len(pending) == 0 {
		return Resettled{Nothing: true}, nil
	}
	by.Others = true
	var out Resettled
	for _, a := range pending {
		held := a.Profile
		if a.Kind == actRename {
			held = a.To
		}
		_, err := p.Hold([]string{held}, by, func() error {
			if !slices.ContainsFunc(p.unsettledActs(canon), func(left act) bool { return left.Seq == a.Seq }) {
				// A peer settled it while this call waited for the lock.
				return nil
			}
			switch a.Kind {
			case actRename:
				lines, err := p.Registry.Move(a.Profile, a.To)
				out.Done = append(out.Done, lines...)
				if err != nil {
					for _, failure := range failures(err) {
						out.Failed = append(out.Failed, failed(false, failure))
					}
					return nil
				}
				out.Done = append(out.Done, fmt.Sprintf("Moved saved data from %s to %s.", a.Profile, a.To))
			case actDelete:
				if p.config.Exists(a.Profile) {
					out.Failed = append(out.Failed, fmt.Sprintf("A new profile named %s exists, so the data of the deleted one was left in "+
						"place. Delete the new profile first to finish removing it.", a.Profile))
					return nil
				}
				if err := p.Registry.Delete(a.Profile); err != nil {
					for _, failure := range failures(err) {
						out.Failed = append(out.Failed, failed(true, failure))
					}
					return nil
				}
				out.Done = append(out.Done, fmt.Sprintf("Removed saved data of the deleted profile %s.", a.Profile))
			}
			p.settled(a.Seq)
			return nil
		})
		if err != nil {
			out.Failed = append(out.Failed, strs.Sentence(err.Error()))
		}
	}
	out.Failed = compactLines(out.Failed)
	return out, nil
}

// Gone returns the deleted profile names whose cleanup is unfinished and that no profile uses again, each with its sentences, so a
// client can list them and offer Settle. An unfinished rename shows on the renamed profile instead.
func (p *Profiles) Gone() map[string][]string {
	j, err := fsx.ReadJSON[journal](p.journalPath())
	if err != nil {
		return nil
	}
	out := map[string][]string{}
	for _, a := range j.Acts {
		if a.State != actDone || a.Settled || a.Kind != actDelete || p.Exists(a.Profile) {
			continue
		}
		if _, seen := out[a.Profile]; !seen {
			out[a.Profile] = p.Unsettled(a.Profile)
		}
	}
	return out
}

// compactLines drops blank and repeated lines, keeping the first of each.
func compactLines(lines []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" && !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	return out
}
