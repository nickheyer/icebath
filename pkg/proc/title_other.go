//go:build !linux && !darwin

package proc

// Names nothing: Windows and the other systems name a process only after its program file, as alpha leaves them
func retitle(string) bool { return false }
