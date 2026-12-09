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
	// The zones of the IANA release Go carries, so every zone loads on a computer that keeps no zone database, such as one running Windows
	_ "time/tzdata"
)

// The zone table of the IANA release that time/tzdata carries, which names every zone it holds: what the time zone picker lists on a
// computer that keeps no zone folder
//
//go:embed zone1970.tab
var zoneTable []byte

// Settings of icebath itself that every part of it reads, kept for each profile
const (
	GeneralKey = "general"
	// IANA name of the zone the profile's dates, times and schedules are in, empty for this computer's own
	Timezone = GeneralKey + ".timezone"
)

// Where the settings of every profile are kept, one setting for the whole settings folder
const (
	StorageKey = "settings"
	BackendKey = StorageKey + ".backend"
)

// general registers icebath's own settings, with the time zone checked when it is saved.
func (c *Config) general() {
	c.Register(Sections{{
		Key:    StorageKey,
		Global: true,
		Title:  "Settings storage",
		About:  "Where settings are kept",
		Group:  GroupApp,
		Order:  25,
		Into:   GeneralKey,
		Settings: []Setting{
			{Key: BackendKey, Title: "Backend", About: "Where every profile's settings come from.", Default: "file",
				Options: Options(Option{Value: "file", Title: "File", About: "Each profile's config.yaml on this computer"},
					Option{Value: "remote", Title: "Remote Config", About: "A settings server your administrator runs"}),
				Env: []string{BackendEnv}, Apply: Restart, Advanced: true},
		},
	}})
	c.Register(Sections{{
		Key:   GeneralKey,
		Title: "General",
		About: "Language, keyboard, mouse and time zone",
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
			return fmt.Errorf("%s is not a time zone icebath knows. Pick a time zone from the list, or type an IANA name such as "+
				"America/New_York or Asia/Tokyo.", name)
		}
		return nil
	}})
}

// Zone the profile's dates, times and schedules are in, nil for this computer's own. An error, with nil, when Timezone names a zone the
// time zone database does not have, such as one ICEBATH_TIMEZONE or a hand edit of the settings file gave, naming what set it
func (c *Config) Zone() (*time.Location, error) {
	name := strings.TrimSpace(c.GetString(Timezone))
	if name == "" {
		return nil, nil
	}
	zone, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("%q, %s, is not a time zone icebath knows, so dates, times and schedules use this computer's own. Use an "+
			"IANA name such as America/New_York or Asia/Tokyo.", name, c.zoneSetBy())
	}
	return zone, nil
}

// What decides the time zone, as an error about it names it: the variable that sets it, the administrator, or Time zone in General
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

// Folders the zones of this computer may be kept in, the folder or the zip of zones ZONEINFO names first
func zoneFolders() []string {
	folders := []string{"/usr/share/zoneinfo", "/usr/share/lib/zoneinfo", "/usr/lib/locale/TZ", "/etc/zoneinfo"}
	if named := os.Getenv("ZONEINFO"); named != "" {
		folders = append([]string{named}, folders...)
	}
	return folders
}

// Zones icebath knows, by name, each with the offset from UTC it has now: those the time zone database of this computer lists, otherwise
// every zone file in its folder or in the zip ZONEINFO names, otherwise, on a computer that keeps none, such as one running Windows, those
// the table of the release icebath carries lists, each of which loads from the database icebath carries. UTC always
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

// Zones the table of the time zone database in the folder names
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

// Zones a zone table names, one a line after the countries it covers and its place, each once in the order of the table. Lines that start
// with # are notes
func tabled(table io.Reader) []string {
	var names []string
	lines := bufio.NewScanner(table)
	for lines.Scan() {
		if fields := strings.Fields(lines.Text()); len(fields) >= 3 && !strings.HasPrefix(fields[0], "#") && !slices.Contains(names, fields[2]) {
			names = append(names, fields[2])
		}
	}
	return names
}

// Zone files of a folder of zones, by their path under it: the files named with a capital first letter that start as a zone file does,
// outside the folders of other formats. A zip of zones, as ZONEINFO may name, is read as the folder it holds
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

// Zone files of a zip of zones, by their path in it, as files lists those of a folder: none when the file is no zip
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

// Whether an entry of a zip starts as a zone file does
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

// Offset of a time from UTC, such as UTC+01:00
func offset(at time.Time) string {
	_, seconds := at.Zone()
	sign := "+"
	if seconds < 0 {
		sign, seconds = "−", -seconds
	}
	return fmt.Sprintf("UTC%s%02d:%02d", sign, seconds/3600, seconds%3600/60)
}
