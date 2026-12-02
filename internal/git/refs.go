package git

import "strings"

// Whether git takes the name for a branch, by the rules of git check-ref-format --branch: no part that starts with a dot or ends with
// .lock, no two dots in a row, no space, control character or any of ~^:?*[\, no @{, not @ or HEAD alone, not starting with a dash or
// ending with a dot, and no slash at either end or two in a row
func BranchName(name string) bool {
	switch {
	case name == "", name == "@", name == "HEAD", strings.HasPrefix(name, "-"), strings.HasSuffix(name, "."),
		strings.Contains(name, ".."), strings.Contains(name, "@{"):
		return false
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; c < ' ' || c == 0x7f || strings.IndexByte(" ~^:?*[\\", c) >= 0 {
			return false
		}
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
