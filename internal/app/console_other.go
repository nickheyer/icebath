//go:build !windows

package app

// Switches nothing: the terminals of the other systems take UTF-8 text as they are
func (a *App) Console() func() {
	return func() {}
}
