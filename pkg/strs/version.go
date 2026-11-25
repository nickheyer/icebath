package strs

import (
	"math/big"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Runs of digits and of letters a version is made of
var versionPart = regexp.MustCompile(`\p{Nd}+|[A-Za-z]+`)

// One numeric or alphabetic segment of a version's sort key
type keyPart struct {
	alpha bool
	num   *big.Int
	text  string
}

// Sort key of a version, what follows a + being build metadata no order reads
func versionKey(version string) []keyPart {
	version, _, _ = strings.Cut(version, "+")
	var key []keyPart
	for _, chunk := range strings.Split(strings.ReplaceAll(version, "-", "."), ".") {
		for _, m := range versionPart.FindAllString(chunk, -1) {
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

// Order of two versions by their sort keys: their numbers compared as numbers, so 1.10 comes after 1.9. A word where the other has a number
// or has ended starts a prerelease, which comes before its release, so 1.0rc1 comes before 1.0 and 1.0.1; zeros past the end of the other
// add nothing, so 1.2 is 1.2.0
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
	// Past the end of the shorter: the first word makes the longer a prerelease of it, the first number past zero a later version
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

// Major and minor of a version, such as 3.12 of 3.12.4, false when it has fewer than two numbers
func MinorVersion(version string) (string, bool) {
	var nums []string
	for _, m := range versionPart.FindAllString(version, -1) {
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
