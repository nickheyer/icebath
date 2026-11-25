// Package monitor has methods by the names of messages that are no messages, as the monitoring of item 49 has As
package monitor

// Watches what is installed for a purpose
type Monitoring struct{}

// A monitoring that watches nothing yet
func New() *Monitoring { return &Monitoring{} }

// Watches for a purpose from now on
func (m *Monitoring) As(purpose string) {}

// Text of a purpose as it is, after watching for it
func (m *Monitoring) T(purpose string) string {
	m.As(purpose)
	return purpose
}
