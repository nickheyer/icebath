package profile

// What this process has under way for a profile that its folder must not move from under, such as a reply being written or a run; empty
// when nothing is. An update or an uninstall that asks this process to end waits for it to end, and the memory of sessions is let go only
// while nothing is. What other processes have under way never counts here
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
