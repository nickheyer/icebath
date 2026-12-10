package vault

// readForeign reads a generic password from the macOS login keychain.
func readForeign(entry Foreign) (string, bool, error) {
	if entry.Service == "" {
		return "", false, nil
	}
	return macKeyring{tool: "/usr/bin/security"}.get(entry.Service, entry.Account)
}
