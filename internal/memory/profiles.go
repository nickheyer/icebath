package memory

import "errors"

// Delete closes the external memory service for a profile being deleted.
func (m *Memory) Delete(profile string) error {
	return m.forget(profile)
}

// Stop closes the external memory service for a profile before its directory moves.
func (m *Memory) Stop(profile string) error {
	return m.forget(profile)
}

// Move closes the service registered under the old profile name so it reopens under the new name on next use.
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
	// Wait for queued profile work to drain (up to drainBound) before closing the service.
	m.settle(profile, drainBound)
	if err := current.service.Close(); err != nil {
		return errors.New("failed to close memory service " + current.name + ": " + err.Error())
	}
	return nil
}
