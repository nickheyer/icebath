package memory

import (
	"errors"
	"time"
)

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
	// Drain queued work and shut down the profile worker regardless of whether an external service is open.
	m.wmu.Lock()
	w := m.workers[profile]
	delete(m.workers, profile)
	m.wmu.Unlock()
	if w != nil {
		sentinel, ok := w.submit(func() {}, writeTask)
		w.shut()
		if ok {
			timer := time.NewTimer(drainBound)
			select {
			case <-sentinel.over:
			case <-timer.C:
				for _, t := range w.tasks() {
					w.cancel(t)
				}
			}
			timer.Stop()
		}
	}
	if !open {
		return nil
	}
	if err := current.service.Close(); err != nil {
		return errors.New("failed to close memory service " + current.name + ": " + err.Error())
	}
	return nil
}
