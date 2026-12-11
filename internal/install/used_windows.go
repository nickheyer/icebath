package install

// runsAsMe reports false on Windows, where no systemd unit names an account.
func runsAsMe(string) bool {
	return false
}
