//go:build !linux && !darwin && !windows

package proc

// What the other systems say of this process: nothing read here, so what the Go runtime says of it is all there is
func ReadSelf() Self {
	return unknown()
}
