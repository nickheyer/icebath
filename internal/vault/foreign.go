package vault

// Entry another program keeps in this computer's keychain, named as the library that wrote it names it: keytar files an entry under the
// attributes service and account, go-keyring under service and username, and they name a Windows credential service/account and
// service:account
type Foreign struct {
	// Service and account of a macOS keychain item
	Service, Account string
	// Attributes of a Secret Service item, by name
	Attributes map[string]string
	// Target of a Windows credential
	Target string
}

// ReadForeign reads the entry of another program from this computer's keychain, never changing it. false when the keychain has no such
// entry or there is no keychain to read
func ReadForeign(entry Foreign) (string, bool, error) {
	return readForeign(entry)
}
