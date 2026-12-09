//go:build !unix && !windows

package proc

// ReadSelf returns every figure unknown on the systems that are neither unix nor Windows. js and wasip1 run the program inside a JavaScript
// or WebAssembly host that gives it no count for its memory, descriptors or processor time, and this package does not build for Plan 9
func ReadSelf() Self {
	return unknown()
}
