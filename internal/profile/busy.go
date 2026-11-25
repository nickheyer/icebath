package profile

// What is under way in a profile of this computer that its folder must not move from under, such as a reply being written or a run; empty
// when nothing is. An update or an uninstall that asks this process to end waits for it to end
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
