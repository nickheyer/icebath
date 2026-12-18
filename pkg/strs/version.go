package strs

import (
	"math/big"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// versionPart matches digit runs or ASCII letter runs in a version string, compiled on first use.
var versionPart = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\p{Nd}+|[A-Za-z]+`) })

// keyPart represents one numeric or alphabetic segment of a version sort key.
type keyPart struct {
	alpha bool
	num   *big.Int
	text  string
}

// versionKey builds a comparison key from a version string, ignoring "+..." build metadata.
func versionKey(version string) []keyPart {
	version, _, _ = strings.Cut(version, "+")
	var key []keyPart
	parts := versionPart()
	for _, chunk := range strings.Split(strings.ReplaceAll(version, "-", "."), ".") {
		for _, m := range parts.FindAllString(chunk, -1) {
			if r, _ := utf8.DecodeRuneInString(m); unicode.Is(unicode.Nd, r) {
				n, _ := new(big.Int).SetString(m, 10)
				if n == nil {
					n = new(big.Int)
				}
				key = append(key, keyPart{num: n})
			} else {
				key = append(key, keyPart{alpha: true, text: m})
			}
		}
	}
	return key
}

// CompareVersions compares two version strings numerically by segment, ignoring build metadata.
// Alphabetic segments mark prereleases (1.0rc1 < 1.0), and trailing zeros are insignificant (1.2 == 1.2.0).
func CompareVersions(a, b string) int {
	ka, kb := versionKey(a), versionKey(b)
	n := min(len(ka), len(kb))
	for i := range n {
		x, y := ka[i], kb[i]
		switch {
		case x.alpha && !y.alpha:
			return -1
		case !x.alpha && y.alpha:
			return 1
		case x.alpha:
			if c := strings.Compare(x.text, y.text); c != 0 {
				return c
			}
		default:
			if c := x.num.Cmp(y.num); c != 0 {
				return c
			}
		}
	}
	// Past the shorter key: an alphabetic segment marks a prerelease, while a nonzero number marks a newer version.
	rest, longer := kb[n:], -1
	if len(ka) > n {
		rest, longer = ka[n:], 1
	}
	for _, part := range rest {
		switch {
		case part.alpha:
			return -longer
		case part.num.Sign() != 0:
			return longer
		}
	}
	return 0
}

// MinorVersion returns the "major.minor" prefix of version, or false if fewer than two numeric segments exist.
func MinorVersion(version string) (string, bool) {
	var nums []string
	for _, m := range versionPart().FindAllString(version, -1) {
		if r, _ := utf8.DecodeRuneInString(m); unicode.Is(unicode.Nd, r) {
			n, _ := new(big.Int).SetString(m, 10)
			if n == nil {
				n = new(big.Int)
			}
			nums = append(nums, n.String())
		}
	}
	if len(nums) < 2 {
		return "", false
	}
	return nums[0] + "." + nums[1], true
}
