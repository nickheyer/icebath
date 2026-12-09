//go:build !windows

package skills

// mbcs and oem: CPython's modules import their decoders from Windows, so elsewhere the import fails and codecs.lookup finds no
// codec for them, the coding line names an unknown encoding and CPython refuses the file, as the scan here does
func codePageModule(module string) (codec, bool) {
	return codec{}, false
}

// CPython registers its search function for the code pages Windows decodes on Windows only
func codePageNamed(name string) (codec, bool) {
	return codec{}, false
}
