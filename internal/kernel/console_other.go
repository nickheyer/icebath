//go:build !windows

package kernel

// Changes nothing, because terminals on the other systems already take UTF-8 text
func (p *Program) console() func() {
	return func() {}
}
