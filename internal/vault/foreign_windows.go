package vault

// Generic credential of the Credential Manager under the entry's target
func readForeign(entry Foreign) (string, bool, error) {
	if entry.Target == "" {
		return "", false, nil
	}
	found, err := winRead(entry.Target)
	if err != nil || found == nil {
		return "", false, err
	}
	return found.value(), true, nil
}
