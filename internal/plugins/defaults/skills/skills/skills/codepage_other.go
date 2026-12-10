//go:build !windows

package skills

// mbcs and oem are Windows-only codecs; on non-Windows platforms codecs.lookup fails and the file is rejected.
func codePageModule(module string) (codec, bool) {
	return codec{}, false
}

// Windows code page lookup is unavailable on non-Windows platforms.
func codePageNamed(name string) (codec, bool) {
	return codec{}, false
}
