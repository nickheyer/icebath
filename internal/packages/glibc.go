package packages

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// glibcRelease matches the glibc version reported by getconf (glibc 2.39) or ldd (ldd (GNU libc) 2.39).
var glibcRelease = regexp.MustCompile(`(?m)(?:^glibc |GNU libc\)? |GLIBC )(\d+)\.(\d+)`)

// glibc returns the host glibc version as (major, minor), probed once per process.
var glibc = sync.OnceValues(func() ([2]int, error) {
	machine := proc.Machine()
	path := machine[pathKey(machine)]
	var said []string
	for _, argv := range [][]string{{"getconf", "GNU_LIBC_VERSION"}, {"ldd", "--version"}} {
		binary := Which(argv[0], path)
		if binary == "" {
			continue
		}
		out, err := run(context.Background(), command{argv: append([]string{binary}, argv[1:]...), env: machine, timeout: 5 * time.Second})
		if err != nil {
			said = append(said, fmt.Sprintf("%s failed: %v", argv[0], err))
			continue
		}
		if version, ok := parseGlibc(out.stdout + out.stderr); ok {
			return version, nil
		}
		said = append(said, argv[0]+" did not report a glibc version")
	}
	if len(said) == 0 {
		return [2]int{}, errors.New("neither getconf nor ldd is available")
	}
	return [2]int{}, errors.New(said[len(said)-1])
})

// parseGlibc extracts the (major, minor) glibc version from getconf or ldd output.
func parseGlibc(text string) ([2]int, bool) {
	m := glibcRelease.FindStringSubmatch(text)
	if m == nil {
		return [2]int{}, false
	}
	major, err1 := strconv.Atoi(m[1])
	minor, err2 := strconv.Atoi(m[2])
	return [2]int{major, minor}, err1 == nil && err2 == nil
}
