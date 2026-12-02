package termux

import (
	"bufio"
	"io"
	"slices"
	"strings"
)

// Packages shipping each file of the prefix's lib folder, by the file's name: what the contents index of the repository says of the
// libraries
type Contents map[string][]string

// Libraries of a contents index ("FILE LOCATION" first, then a path and the packages shipping it, comma separated, each perhaps after its
// section and a slash): the files directly in the prefix's lib folder
func ReadContents(r io.Reader) (Contents, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), longestLine)
	prefix := Root + "/lib/"
	out := Contents{}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		cut := strings.LastIndexAny(line, " \t")
		if cut < 0 {
			continue
		}
		path, locations := strings.TrimSpace(line[:cut]), strings.TrimSpace(line[cut+1:])
		name, ok := strings.CutPrefix(strings.TrimPrefix(path, "/"), prefix)
		if !ok || name == "" || strings.Contains(name, "/") {
			continue
		}
		for _, location := range strings.Split(locations, ",") {
			location = strings.TrimSpace(location)
			if i := strings.LastIndexByte(location, '/'); i >= 0 {
				location = location[i+1:]
			}
			if location != "" && !slices.Contains(out[name], location) {
				out[name] = append(out[name], location)
			}
		}
	}
	return out, scanner.Err()
}
