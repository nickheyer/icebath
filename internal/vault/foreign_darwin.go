package vault

// Generic password of the login keychain under the entry's service and account
func readForeign(entry Foreign) (string, bool, error) {
	if entry.Service == "" {
		return "", false, nil
	}
	return macKeyring{tool: "/usr/bin/security"}.get(entry.Service, entry.Account)
}
