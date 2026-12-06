//go:build !darwin && !windows

package vault

// Item of the Secret Service with the entry's attributes in any collection, unlocked first, its secret read through a session. Nothing is
// made: no collection, no item
func readForeign(entry Foreign) (string, bool, error) {
	if len(entry.Attributes) == 0 || viable() != nil {
		return "", false, nil
	}
	c, err := dialSession()
	if err != nil {
		return "", false, nil
	}
	defer c.Close()
	out, err := ssCall(c, ssPath, ssService, "SearchItems", "a{ss}", entry.Attributes)
	if err != nil || len(out) < 2 {
		return "", false, err
	}
	unlocked, _ := out[0].([]any)
	locked, _ := out[1].([]any)
	var item objectPath
	switch {
	case len(unlocked) > 0:
		item, _ = unlocked[0].(objectPath)
	case len(locked) > 0:
		item, _ = locked[0].(objectPath)
		if dismissed, err := ssUnlock(c, item); err != nil || dismissed {
			return "", false, err
		}
	}
	if item == "" {
		return "", false, nil
	}
	session, err := ssOpenSession(c)
	if err != nil {
		return "", false, err
	}
	secret, err := ssCall(c, item, ssItem, "GetSecret", "o", session.path)
	if err != nil {
		return "", false, err
	}
	value, err := session.open(secret[0].([]any))
	if err != nil {
		return "", false, err
	}
	return string(value), true, nil
}
