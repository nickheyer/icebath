//go:build !windows

package kernel

// console is a no-op on non-Windows systems where terminals already support UTF-8.
func (p *Program) console() func() {
	return func() {}
}
