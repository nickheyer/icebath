package server

// owner reports no owner on Windows, where a rewrite keeps the folder's access rules.
func owner(string, string) (uid, gid int, ok bool) { return 0, 0, false }

// keepOwner does nothing on Windows, where files carry no POSIX owner to restore.
func keepOwner(string, int, int, bool) {}
