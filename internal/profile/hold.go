package profile

// Runs the work, such as a restore writing over what the profiles keep, as one act on their folders: every other act of every process waits
// for it, nothing is done while something runs for one of them here or in another process, which the refusal names, nor while other terminals
// are on them unless the one asking says to go ahead: the count of those terminals then, and no error. Every process stops its work on the
// profiles before the work and reads them afresh after it
func (p *Profiles) Hold(names []string, by Asking, work func() error) (int, error) {
	var held, made []string
	for _, name := range names {
		if p.Exists(name) {
			held = append(held, name)
		} else {
			made = append(made, name)
		}
	}
	switch {
	case len(held) > 0:
		windows, err := p.act(actReplace, held, "", by, nil, func() (bool, error) { return true, work() })
		if err == nil && windows == 0 && len(made) > 0 {
			p.act(actCreate, made, "", by, nil, func() (bool, error) { return true, nil })
		}
		return windows, err
	case len(made) > 0:
		return p.act(actCreate, made, "", by, nil, func() (bool, error) { return true, work() })
	}
	return 0, work()
}
