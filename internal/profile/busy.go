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
