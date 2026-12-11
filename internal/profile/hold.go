package profile

import "context"

// Hold runs work (such as a restore) under a serialized cross-process profile lock, stopping peer work first and reloading afterward.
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
		windows, err := p.act(context.Background(), actReplace, held, "", by, nil, func() (bool, error) { return true, work() })
		if err == nil && windows == 0 && len(made) > 0 {
			p.act(context.Background(), actCreate, made, "", by, nil, func() (bool, error) { return true, nil })
		}
		return windows, err
	case len(made) > 0:
		return p.act(context.Background(), actCreate, made, "", by, nil, func() (bool, error) { return true, work() })
	}
	return 0, work()
}
