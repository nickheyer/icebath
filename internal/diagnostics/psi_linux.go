//go:build linux

package diagnostics

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// psiRoot is the folder holding Linux pressure stall information files.
const psiRoot = "/proc/pressure"

// stall reads the 10 and 60 second "some" and "full" stall percentages for resource from /proc/pressure, whose lines read
// "some avg10=0.00 avg60=0.00 avg300=0.00 total=0". It returns nil when the file is missing or unparsable.
func stall(resource string) *Stall {
	data, err := os.ReadFile(filepath.Join(psiRoot, resource))
	if err != nil {
		return nil
	}
	s, found := &Stall{}, false
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "some" && fields[0] != "full" {
			continue
		}
		for _, pair := range fields[1:] {
			key, value, _ := strings.Cut(pair, "=")
			n, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return nil
			}
			switch fields[0] + " " + key {
			case "some avg10":
				s.SomeAvg10, found = n, true
			case "some avg60":
				s.SomeAvg60, found = n, true
			case "full avg10":
				s.FullAvg10, found = n, true
			case "full avg60":
				s.FullAvg60, found = n, true
			}
		}
	}
	if !found {
		return nil
	}
	return s
}
