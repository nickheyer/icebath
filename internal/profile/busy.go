package profile

// Busy returns why this process cannot allow any profile directory to move or be deleted right now, or empty if idle.
func (p *Profiles) Busy() string {
	names, err := p.List()
	if err != nil {
		return ""
	}
	for _, name := range names {
		if why := p.Holds(name); why != "" {
			return why
		}
	}
	return ""
}

// Awaited returns the first work of any profile that starts a turn later, such as a background delegation or a background command whose
// completion is reported, or empty when there is none.
func (p *Profiles) Awaited() string {
	names, err := p.List()
	if err != nil {
		return ""
	}
	for _, name := range names {
		if why := p.Pending(name); why != "" {
			return why
		}
	}
	return ""
}

// Backgrounded returns the first background work of any profile still running, which a suspended machine would freeze, or empty when
// there is none.
func (p *Profiles) Backgrounded() string {
	names, err := p.List()
	if err != nil {
		return ""
	}
	for _, name := range names {
		if why := p.Backgrounds(name); why != "" {
			return why
		}
	}
	return ""
}
