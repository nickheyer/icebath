package config

import (
	"archive/zip"
	"bufio"
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	// Embed Go's tzdata so time zones load on systems without a local zone database (such as Windows).
	_ "time/tzdata"
)

// Embedded IANA zone table used to populate the time zone picker when no system zone database is present.
//
//go:embed zone1970.tab
var zoneTable []byte

// General settings keys.
const (
	GeneralKey = "general"
	// Timezone stores the profile's IANA time zone name, or "" for the host's local time zone.
	Timezone = GeneralKey + ".timezone"
)

// Storage settings keys (shared across all profiles).
const (
	StorageKey = "settings"
	BackendKey = StorageKey + ".backend"
)

// general registers icebath's built-in storage and general settings.
func (c *Config) general() {
	c.Register(Sections{{
		Key:    StorageKey,
		Global: true,
		Title:  "Settings storage",
		About:  "Where settings are stored",
		Group:  GroupApp,
		Order:  25,
		Into:   GeneralKey,
		Settings: []Setting{
			{Key: BackendKey, Title: "Backend", About: "Source of settings for each profile.", Default: "file",
				Options: Options(Option{Value: "file", Title: "File", About: "Each profile's config.yaml on this computer"},
					Option{Value: "remote", Title: "Remote Config", About: "A remote settings server managed by your administrator"}),
				Env: []string{BackendEnv}, Apply: Restart, Advanced: true},
		},
	}})
	c.Register(Sections{{
		Key:   GeneralKey,
		Title: "General",
		About: "Language, time zone, and input preferences",
		Group: GroupApp,
		Order: 20,
		Settings: []Setting{
			{Key: Timezone, Title: "Time zone", About: "The time zone for dates, times and schedules.", Default: "", Empty: true,
				Env: []string{"ICEBATH_TIMEZONE"}, Names: zones},
		},
	}})
	c.Guard(Timezone, Guard{Check: func(_ *Config, _ string, value any) error {
		name, _ := value.(string)
		if name = strings.TrimSpace(name); name == "" {
			return nil
		}
		if _, err := time.LoadLocation(name); err != nil {
			return fmt.Errorf("%s is not a known time zone. Pick a time zone from the list, or enter an IANA name such as "+
				"America/New_York or Asia/Tokyo.", name)
		}
		return nil
	}})
}

// Zone returns the profile's configured *time.Location, or nil to use the host's local time zone.
func (c *Config) Zone() (*time.Location, error) {
	name := strings.TrimSpace(c.GetString(Timezone))
	if name == "" {
		return nil, nil
	}
	zone, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("%q (%s) is not a known time zone, so dates, times and schedules use the host time zone. Use an "+
			"IANA name such as America/New_York or Asia/Tokyo.", name, c.zoneSetBy())
	}
	return zone, nil
}

// zoneSetBy describes the source of the Timezone setting for error messages.
func (c *Config) zoneSetBy() string {
	_, setting, ok := c.Setting(Timezone)
	if !ok {
		return "set as Time zone in General"
	}
	switch source, variable := c.Source(setting); source {
	case FromEnvironment:
		return "set by " + variable
	case FromManaged:
		return "set by your administrator as Time zone in General"
	}
	return "set as Time zone in General"
}

// zoneFolders returns candidate directories or archives for system time zone data, prioritizing ZONEINFO.
func zoneFolders() []string {
	folders := []string{"/usr/share/zoneinfo", "/usr/share/lib/zoneinfo", "/usr/lib/locale/TZ", "/etc/zoneinfo"}
	if named := os.Getenv("ZONEINFO"); named != "" {
		folders = append([]string{named}, folders...)
	}
	return folders
}

// zones lists available IANA time zones with their current UTC offsets.
func zones() []Option {
	var names []string
	for _, folder := range zoneFolders() {
		if names = listed(folder); len(names) > 0 {
			break
		}
		if names = files(folder); len(names) > 0 {
			break
		}
	}
	if len(names) == 0 {
		names = tabled(bytes.NewReader(zoneTable))
	}
	if !slices.Contains(names, "UTC") {
		names = append(names, "UTC")
	}
	slices.Sort(names)
	now := time.Now()
	options := make([]Option, 0, len(names))
	for _, name := range names {
		zone, err := time.LoadLocation(name)
		if err != nil {
			continue
		}
		options = append(options, Option{Value: name, Title: strings.ReplaceAll(name, "_", " "), About: offset(now.In(zone))})
	}
	return options
}

// listed reads time zone names from zone1970.tab or zone.tab in folder.
func listed(folder string) []string {
	file, err := os.Open(filepath.Join(folder, "zone1970.tab"))
	if err != nil {
		if file, err = os.Open(filepath.Join(folder, "zone.tab")); err != nil {
			return nil
		}
	}
	defer file.Close()
	return tabled(file)
}

// tabled parses unique time zone names from a zone1970.tab-formatted reader, ignoring '#' comments. A table that cannot be read to the
// end yields nil, so the caller moves on to the next source instead of offering a partial list.
func tabled(table io.Reader) []string {
	var names []string
	lines := bufio.NewScanner(table)
	for lines.Scan() {
		if fields := strings.Fields(lines.Text()); len(fields) >= 3 && !strings.HasPrefix(fields[0], "#") && !slices.Contains(names, fields[2]) {
			names = append(names, fields[2])
		}
	}
	if lines.Err() != nil {
		return nil
	}
	return names
}

// files lists time zone names from TZif files in folder or a ZONEINFO zip archive.
func files(folder string) []string {
	if info, err := os.Stat(folder); err == nil && info.Mode().IsRegular() {
		return zipped(folder)
	}
	var names []string
	filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case entry.IsDir() && (entry.Name() == "posix" || entry.Name() == "right"):
			return filepath.SkipDir
		case entry.IsDir() || entry.Name()[0] < 'A' || entry.Name()[0] > 'Z':
			return nil
		}
		head := make([]byte, 4)
		file, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer file.Close()
		if n, _ := file.Read(head); n == 4 && string(head) == "TZif" {
			rel, _ := filepath.Rel(folder, path)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	return names
}

// zipped lists time zone names from TZif entries inside a zip archive.
func zipped(path string) []string {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return nil
	}
	defer archive.Close()
	var names []string
	for _, entry := range archive.File {
		first, _, _ := strings.Cut(entry.Name, "/")
		base := entry.Name[strings.LastIndex(entry.Name, "/")+1:]
		if entry.FileInfo().IsDir() || first == "posix" || first == "right" || base == "" || base[0] < 'A' || base[0] > 'Z' {
			continue
		}
		if zoneFile(entry) {
			names = append(names, entry.Name)
		}
	}
	return names
}

// zoneFile reports whether a zip entry starts with the TZif magic header.
func zoneFile(entry *zip.File) bool {
	file, err := entry.Open()
	if err != nil {
		return false
	}
	defer file.Close()
	head := make([]byte, 4)
	_, err = io.ReadFull(file, head)
	return err == nil && string(head) == "TZif"
}

// offset formats the UTC offset at time at (for example, UTC+01:00).
func offset(at time.Time) string {
	_, seconds := at.Zone()
	sign := "+"
	if seconds < 0 {
		sign, seconds = "−", -seconds
	}
	return fmt.Sprintf("UTC%s%02d:%02d", sign, seconds/3600, seconds%3600/60)
}
