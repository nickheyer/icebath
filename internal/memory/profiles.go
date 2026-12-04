package memory

import "errors"

// Closes the outside service of the deleted profile, whose notes and writes waiting go with its folder
func (m *Memory) Delete(profile string) error {
	return m.forget(profile)
}

// Closes the outside service of the profile before its folder moves, which it may hold files in
func (m *Memory) Stop(profile string) error {
	return m.forget(profile)
}

// Closes the service open under the old name. It opens again under the new name on its next use
func (m *Memory) Move(old, _ string) ([]string, error) {
	return nil, m.forget(old)
}

func (m *Memory) forget(profile string) error {
	m.mu.Lock()
	current, open := m.open[profile]
	delete(m.open, profile)
	m.mu.Unlock()
	if !open {
		return nil
	}
	// The service closes after what was queued for it ran, in order, as a service let go does, for as long as a close waits at most
	m.settle(profile, drainBound)
	if err := current.service.Close(); err != nil {
		return errors.New("The memory service " + current.name + " did not close: " + err.Error())
	}
	return nil
}
