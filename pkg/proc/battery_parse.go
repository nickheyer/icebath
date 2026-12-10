package proc

import (
	"encoding/xml"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// cell stores raw sysfs attributes for a single power supply battery.
type cell struct {
	energyNow, energyFull, chargeNow, chargeFull, power, current, capacity, empty int64
	hasEnergy, hasCharge, hasCapacity, hasPower, hasCurrent, hasEmpty             bool
	status                                                                        string
}

// powerSupplies aggregates internal batteries and AC/USB line state under root, ignoring device-scoped and absent batteries.
// Charge is derived from summed energy, summed charge, or mean capacity; remaining time from energy/power, charge/current, or time_to_empty_now.
func powerSupplies(root string) (Battery, bool) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return Battery{}, false
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	var cells []cell
	line := -1
	for _, name := range names {
		dir := filepath.Join(root, name)
		kind := strings.ToLower(fileText(filepath.Join(dir, "type")))
		lower := strings.ToLower(name)
		switch {
		case kind == "battery" || kind == "" && (strings.HasPrefix(name, "BAT") || strings.Contains(lower, "battery")):
			if strings.EqualFold(fileText(filepath.Join(dir, "scope")), "device") {
				continue
			}
			if present, ok := fileNumber(filepath.Join(dir, "present")); ok && present == 0 {
				continue
			}
			cells = append(cells, readCell(dir))
		case kind == "mains" || strings.HasPrefix(kind, "usb") || kind == "" && (strings.HasPrefix(name, "AC") || strings.HasPrefix(name, "ADP")):
			if online, ok := fileNumber(filepath.Join(dir, "online")); ok {
				line = max(line, 0)
				if online >= 1 {
					line = 1
				}
			}
		}
	}
	if len(cells) == 0 {
		return Battery{}, false
	}
	b := Battery{Percent: chargeOf(cells), Cells: len(cells)}
	draining, holding := false, false
	for _, c := range cells {
		switch c.status {
		case "discharging":
			draining = true
		case "charging":
			b.Charging, holding = true, true
		case "full", "not charging":
			holding = true
		}
	}
	switch {
	case line == 1:
		b.Plugged = true
	case line == 0:
		b.Draining = true
	case draining:
		b.Draining = true
	case holding:
		b.Plugged = true
	}
	if b.Draining {
		b.Left = leftOf(cells)
	}
	return b, true
}

// readCell reads battery metrics from a single sysfs power_supply directory.
func readCell(dir string) cell {
	var c cell
	number := func(name string, into *int64, has *bool) { *into, *has = fileNumber(filepath.Join(dir, name)) }
	var now, full bool
	number("energy_now", &c.energyNow, &now)
	number("energy_full", &c.energyFull, &full)
	c.hasEnergy = now && full && c.energyFull > 0
	number("charge_now", &c.chargeNow, &now)
	number("charge_full", &c.chargeFull, &full)
	c.hasCharge = now && full && c.chargeFull > 0
	number("capacity", &c.capacity, &c.hasCapacity)
	c.hasCapacity = c.hasCapacity && c.capacity >= 0
	number("power_now", &c.power, &c.hasPower)
	number("current_now", &c.current, &c.hasCurrent)
	number("time_to_empty_now", &c.empty, &c.hasEmpty)
	c.status = strings.ToLower(fileText(filepath.Join(dir, "status")))
	return c
}

// chargeOf computes the combined battery percentage across cells, or -1 if unavailable.
func chargeOf(cells []cell) int {
	sum := func(of func(cell) (int64, int64, bool)) (float64, bool) {
		var now, full int64
		for _, c := range cells {
			n, f, ok := of(c)
			if !ok {
				return 0, false
			}
			now, full = now+n, full+f
		}
		return 100 * float64(now) / float64(full), full > 0
	}
	if percent, ok := sum(func(c cell) (int64, int64, bool) { return c.energyNow, c.energyFull, c.hasEnergy }); ok {
		return rounded(percent)
	}
	if percent, ok := sum(func(c cell) (int64, int64, bool) { return c.chargeNow, c.chargeFull, c.hasCharge }); ok {
		return rounded(percent)
	}
	var total float64
	counted := 0
	for _, c := range cells {
		switch {
		case c.hasEnergy:
			total += 100 * float64(c.energyNow) / float64(c.energyFull)
		case c.hasCharge:
			total += 100 * float64(c.chargeNow) / float64(c.chargeFull)
		case c.hasCapacity:
			total += float64(c.capacity)
		default:
			continue
		}
		counted++
	}
	if counted == 0 {
		return -1
	}
	return rounded(total / float64(counted))
}

// leftOf estimates remaining discharge duration from summed energy/power, charge/current, or the longest cell estimate.
func leftOf(cells []cell) time.Duration {
	hours := func(of func(cell) (int64, int64, bool)) (time.Duration, bool) {
		var stored, rate int64
		for _, c := range cells {
			s, r, ok := of(c)
			if !ok {
				return 0, false
			}
			stored, rate = stored+s, rate+abs(r)
		}
		if rate <= 0 {
			return 0, false
		}
		return time.Duration(float64(stored) / float64(rate) * float64(time.Hour)).Round(time.Minute), true
	}
	if left, ok := hours(func(c cell) (int64, int64, bool) { return c.energyNow, c.power, c.hasEnergy && c.hasPower }); ok {
		return left
	}
	if left, ok := hours(func(c cell) (int64, int64, bool) { return c.chargeNow, c.current, c.hasCharge && c.hasCurrent }); ok {
		return left
	}
	var longest int64
	for _, c := range cells {
		if c.hasEmpty {
			longest = max(longest, c.empty)
		}
	}
	return time.Duration(longest) * time.Second
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// rounded clamps and rounds a percentage to [0, 100], returning -1 for NaN or Inf.
func rounded(percent float64) int {
	if math.IsNaN(percent) || math.IsInf(percent, 0) {
		return -1
	}
	return int(max(0, min(100, math.Round(percent))))
}

// profileSaves reports whether the Linux ACPI platform profile is set to low-power.
func profileSaves(profile string) bool {
	return strings.TrimSpace(profile) == "low-power"
}

// acpiBattery builds a Battery from FreeBSD ACPI sysctl values (-1 indicates an unavailable field).
func acpiBattery(life, minutes, state, units, line int) (Battery, bool) {
	if units == 0 || life < 0 && state < 0 {
		return Battery{}, false
	}
	b := Battery{Percent: -1, Cells: max(units, 0)}
	if life >= 0 {
		b.Percent = min(life, 100)
	}
	b.Charging = state >= 0 && state&2 != 0
	switch {
	case line == 1:
		b.Plugged = true
	case line == 0:
		b.Draining = true
	case state >= 0 && state&1 != 0:
		b.Draining = true
	case b.Charging:
		b.Plugged = true
	}
	if minutes > 0 {
		b.Left = time.Duration(minutes) * time.Minute
	}
	return b, true
}

// systemPower converts Windows SYSTEM_POWER_STATUS fields into a Battery, returning false if no battery is present.
func systemPower(line, flag, percent, saver uint8, seconds uint32) (Battery, bool) {
	if flag&128 != 0 {
		return Battery{}, false
	}
	b := Battery{Percent: -1, Saver: saver == 1, Charging: flag&8 != 0}
	if percent <= 100 {
		b.Percent = int(percent)
	}
	switch line {
	case 0:
		b.Draining = true
	case 1:
		b.Plugged = true
	}
	if seconds != math.MaxUint32 {
		b.Left = time.Duration(seconds) * time.Second
	}
	return b, true
}

var (
	pmsetSource  = regexp.MustCompile(`Now drawing from '([^']+)'`)
	pmsetLine    = regexp.MustCompile(`^ -(.*?)(?: ?\(id=-?\d+\))?\t(.*)$`)
	pmsetPercent = regexp.MustCompile(`^(\d+)%; `)
	pmsetLeft    = regexp.MustCompile(`; (\d+):(\d\d) remaining`)
	pmsetSaver   = regexp.MustCompile(`(?m)^\s*(lowpowermode|powermode)\s+(-?\d+)\s*$`)
)

// pmsetStates maps pmset -g batt status prefixes to charging state.
var pmsetStates = []struct {
	state    string
	charging bool
}{{"finishing charge", true}, {"charged", false}, {"charging", true}, {"AC attached", false}, {"discharging", false}}

// pmsetBattery parses pmset -g batt output for internal batteries, falling back to the first non-UPS source if none match InternalBattery.
func pmsetBattery(text string) (Battery, bool) {
	source := ""
	if m := pmsetSource.FindStringSubmatch(text); m != nil {
		source = m[1]
	}
	var named, other [][]string
	for line := range strings.Lines(text) {
		m := pmsetLine.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
		switch {
		case m == nil:
		case strings.Contains(m[1], "InternalBattery"):
			named = append(named, m)
		default:
			other = append(other, m)
		}
	}
	lines := named
	if len(lines) == 0 && len(other) > 0 && source != "UPS Power" {
		lines = other[:1]
	}
	if len(lines) == 0 {
		return Battery{}, false
	}
	rest := lines[0][2]
	b := Battery{Percent: -1, Cells: len(lines)}
	if m := pmsetPercent.FindStringSubmatch(rest); m != nil {
		b.Percent, _ = strconv.Atoi(m[1])
		b.Percent = min(b.Percent, 100)
		rest = rest[len(m[0]):]
	}
	for _, s := range pmsetStates {
		if strings.HasPrefix(rest, s.state) {
			b.Charging = s.charging
			break
		}
	}
	if m := pmsetLeft.FindStringSubmatch(rest); m != nil {
		hours, _ := strconv.Atoi(m[1])
		minutes, _ := strconv.Atoi(m[2])
		b.Left = time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute
	}
	b.Plugged, b.Draining = source == "AC Power", source == "Battery Power"
	return b, true
}

// pmsetSaves parses pmset -g output to report whether Low Power Mode is enabled and whether the setting was present.
func pmsetSaves(text string) (saves, told bool) {
	m := pmsetSaver.FindStringSubmatch(text)
	if m == nil {
		return false, false
	}
	return m[2] == "1", true
}

// pmsetSources parses pmset -g ps -xml property lists for internal batteries; returns read=false if no valid plist was found.
func pmsetSources(text string) (b Battery, has, read bool) {
	cells := 0
	for _, part := range strings.Split(text, "<?xml")[1:] {
		dict, ok := plistDict("<?xml" + part)
		if !ok {
			continue
		}
		read = true
		if kind, _ := dict["Type"].(string); kind != "InternalBattery" {
			continue
		}
		number := func(key string) int {
			if n, ok := dict[key].(int64); ok {
				return int(n)
			}
			return -1
		}
		state, _ := dict["Power Source State"].(string)
		charging, _ := dict["Is Charging"].(bool)
		present, told := dict["Is Present"].(bool)
		found, ok := powerSource(number("Current Capacity"), number("Max Capacity"), state, charging, number("Time to Empty"), present || !told)
		if !ok {
			continue
		}
		cells++
		if !has {
			b, has = found, true
		}
	}
	b.Cells = cells
	return b, has, read
}

// plistDict parses the first top-level <dict> from an XML plist into a map, skipping nested collections.
func plistDict(doc string) (map[string]any, bool) {
	d := xml.NewDecoder(strings.NewReader(doc))
	for {
		token, err := d.Token()
		if err != nil {
			return nil, false
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "dict" {
			return plistEntries(d)
		}
	}
}

// plistEntries decodes key/value pairs inside an open XML plist <dict> element.
func plistEntries(d *xml.Decoder) (map[string]any, bool) {
	out := map[string]any{}
	key := ""
	for {
		token, err := d.Token()
		if err != nil {
			return nil, false
		}
		switch t := token.(type) {
		case xml.EndElement:
			if t.Name.Local == "dict" {
				return out, true
			}
		case xml.StartElement:
			var text string
			switch t.Name.Local {
			case "key", "string", "integer", "real":
				if d.DecodeElement(&text, &t) != nil {
					return nil, false
				}
			default:
				if d.Skip() != nil {
					return nil, false
				}
			}
			switch t.Name.Local {
			case "key":
				key = text
			case "string":
				out[key] = text
			case "integer":
				if n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); err == nil {
					out[key] = n
				}
			case "real":
				if f, err := strconv.ParseFloat(strings.TrimSpace(text), 64); err == nil {
					out[key] = f
				}
			case "true", "false":
				out[key] = t.Name.Local == "true"
			}
		}
	}
}

// powerSource converts IOKit power source attributes into a Battery, returning false if not present.
func powerSource(current, most int, state string, charging bool, minutes int, present bool) (Battery, bool) {
	if !present {
		return Battery{}, false
	}
	b := Battery{Percent: -1, Charging: charging, Cells: 1}
	switch {
	case most > 0 && current >= 0:
		b.Percent = rounded(100 * float64(current) / float64(most))
	case current >= 0:
		b.Percent = min(current, 100)
	}
	switch state {
	case "AC Power":
		b.Plugged = true
	case "Battery Power":
		b.Draining = true
	}
	if minutes > 0 {
		b.Left = time.Duration(minutes) * time.Minute
	}
	return b, true
}

// fileText reads and trims a small file, returning "" on error.
func fileText(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// fileNumber parses a base-10 integer from a small file.
func fileNumber(path string) (int64, bool) {
	n, err := strconv.ParseInt(fileText(path), 10, 64)
	return n, err == nil
}
