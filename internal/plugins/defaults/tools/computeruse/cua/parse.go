package cua

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/images"
)

// whole extracts an integer from a JSON number or digit string, rejecting booleans.
func whole(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n == math.Trunc(n) && !math.IsInf(n, 0) {
			return int(n), true
		}
	case int:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return int(i), err == nil
	}
	return 0, false
}

func positive(v any) (int, bool) {
	n, ok := whole(v)
	return n, ok && n > 0
}

// show formats a value in Python-style text, returning empty string for nil.
func show(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case float64:
		if t == math.Trunc(t) && !math.IsInf(t, 0) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	}
	text, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(text)
}

// Title prefixes for desktop shell helper windows that do not represent user apps.
var shellTitles = []string{"@!", "Desktop", "gnome-shell", "GNOME Shell", "xfce4-panel"}

func realWindow(w map[string]any) bool {
	title, ok := w["title"].(string)
	if !ok {
		return w["title"] != nil
	}
	for _, p := range shellTitles {
		if strings.HasPrefix(strings.ToLower(title), strings.ToLower(p)) {
			return false
		}
	}
	return true
}

// zUninformative reports whether all windows share the same z_index.
func zUninformative(windows []map[string]any) bool {
	seen := map[string]bool{}
	for _, w := range windows {
		seen[show(cmp.Or(w["z_index"], any(0.0)))] = true
	}
	return len(seen) <= 1
}

func zValue(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case bool:
		if n {
			return 1
		}
	}
	return 0
}

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

var (
	// xpropWindow takes the hexadecimal ID that xprop prints after "window id #".
	xpropWindow = lazyRegexp(`window id # (0x[0-9a-fA-F]+)`)
	// xpropHex takes the first hexadecimal number in xprop output.
	xpropHex = lazyRegexp(`(0x[0-9a-fA-F]+)`)
)

// xpropActive parses the hexadecimal window ID from xprop _NET_ACTIVE_WINDOW output.
func xpropActive(stdout string) (int64, bool) {
	m := xpropWindow().FindStringSubmatch(stdout)
	if m == nil {
		m = xpropHex().FindStringSubmatch(stdout)
	}
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1][2:], 16, 64)
	return n, err == nil
}

// elementLine matches element lines in get_window_state markdown output (index, role, and label). Without IgnoreCase, RE2 or
// ECMAScript, regexp2 keeps \s, \w and \d as Unicode categories and [^"], [^)] and [^\s\[\]] as negated sets, so it never builds or folds
// a range up to U+10FFFF for this pattern.
var elementLine = sync.OnceValue(func() *regexp2.Regexp {
	return regexp2.MustCompile(`^\s*(?:-\s+)?\[([0-9]+)\]\s+(\w+)(?:\s*=\s*"([^"]*)"|\s+"([^"]*)"|\s+\((?!\d+\))([^)]*)\))?`+
		`(?:\s+(?:\(\d+\)\s+)?id=([^\s\[\]]+))?`, regexp2.Multiline|regexp2.Unicode)
})

// treeElements parses element metadata from markdown when structured element data is absent.
func treeElements(markdown string) []Element {
	out := []Element{}
	lines := elementLine()
	m, _ := lines.FindStringMatch(markdown)
	for m != nil {
		g := m.Groups()
		index, _ := strconv.Atoi(g[1].String())
		label := ""
		for _, i := range []int{3, 4, 5, 6} {
			if s := g[i].String(); s != "" {
				label = s
				break
			}
		}
		out = append(out, Element{Index: index, Role: g[2].String(), Label: label})
		m, _ = lines.FindNextMatch(m)
	}
	return out
}

// structuredElements parses elements and bounding boxes from structured driver output.
func structuredElements(raw []any) []Element {
	out := []Element{}
	for _, r := range raw {
		obj, ok := r.(map[string]any)
		if !ok {
			continue
		}
		var index int
		switch v := obj["element_index"].(type) {
		case bool:
			if v {
				index = 1
			}
		default:
			n, ok := whole(v)
			if !ok {
				continue
			}
			index = n
		}
		e := Element{Index: index}
		e.Role, _ = obj["role"].(string)
		e.Label, _ = obj["label"].(string)
		e.Token, _ = obj["element_token"].(string)
		if frame, ok := obj["frame"].(map[string]any); ok && len(frame) > 0 {
			var b [4]int
			valid := true
			for i, k := range []string{"x", "y", "w", "h"} {
				v, has := frame[k]
				if !has {
					continue
				}
				n, ok := whole(v)
				if !ok {
					valid = false
					break
				}
				b[i] = n
			}
			if valid {
				e.Bounds = b
			}
		}
		out = append(out, e)
	}
	return out
}

// dimensions returns the pixel width and height of raw image bytes from their header, read through the guarded images reader, or
// 0, 0 when the header cannot be read.
func dimensions(raw []byte) (int, int) {
	width, height, err := images.Size(raw, "")
	if err != nil || width <= 0 || height <= 0 {
		return 0, 0
	}
	return width, height
}

// metrics returns decoded byte size and pixel dimensions for a base64 screenshot.
func metrics(b64 string, width, height int) (int, int, int) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return len(b64) * 3 / 4, width, height
	}
	if w, h := dimensions(raw); w != 0 && h != 0 {
		return len(raw), w, h
	}
	return len(raw), width, height
}

// chordSplit matches the plus or minus signs joining the keys in a chord.
var chordSplit = lazyRegexp(`[+\-]`)

// keyCombo splits a key chord such as "cmd+s" or "ctrl-alt-t" into the primary key and modifier list.
func keyCombo(keys string) (string, []string) {
	modifiers := []string{}
	key := ""
	for _, part := range chordSplit().Split(keys, -1) {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		normalized := part
		switch part {
		case "command":
			normalized = "cmd"
		case "alt":
			normalized = "option"
		case "control":
			normalized = "ctrl"
		}
		if slices.Contains([]string{"cmd", "shift", "option", "ctrl", "fn"}, normalized) {
			modifiers = append(modifiers, normalized)
		} else {
			key = part
		}
	}
	return key, modifiers
}

// imageOf extracts the base64 screenshot and MIME type from an envelope.
func imageOf(e *Result) (string, string) {
	if len(e.Images) > 0 && e.Images[0] != "" {
		mime := ""
		if len(e.Mimes) > 0 {
			mime = e.Mimes[0]
		}
		return e.Images[0], mime
	}
	shot, _ := e.Structured["screenshot_png_b64"].(string)
	if shot == "" {
		shot, _ = e.Structured["png_b64"].(string)
	}
	if shot == "" {
		return "", ""
	}
	mime, _ := e.Structured["screenshot_mime_type"].(string)
	if mime == "" {
		mime, _ = e.Structured["mime_type"].(string)
	}
	return shot, mime
}

// ingest normalizes list_windows entries, filtering out rows missing valid positive pid or window_id.
func ingest(raw []any) []map[string]any {
	out := []map[string]any{}
	for _, r := range raw {
		w, ok := r.(map[string]any)
		if !ok {
			continue
		}
		pid, okPID := positive(w["pid"])
		window, okWindow := positive(w["window_id"])
		if !okPID || !okWindow {
			continue
		}
		app, _ := w["app_name"].(string)
		title, _ := w["title"].(string)
		z := any(0.0)
		switch w["z_index"].(type) {
		case float64:
			z = w["z_index"]
		}
		out = append(out, map[string]any{"app_name": app, "pid": pid, "window_id": window, "off_screen": w["is_on_screen"] == false, "title": title,
			"z_index": z})
	}
	return out
}

// windowsOf extracts the window slice from structured or legacy response shapes.
func windowsOf(e *Result) []any {
	data, _ := e.Data.(map[string]any)
	for _, c := range []struct {
		container map[string]any
		keys      []string
	}{{e.Structured, []string{"windows"}}, {data, []string{"windows", "_legacy_windows"}}} {
		for _, k := range c.keys {
			if list, ok := c.container[k].([]any); ok && len(list) > 0 {
				return list
			}
		}
	}
	return []any{}
}

// appsOf extracts unique named applications and their PIDs in window order.
func appsOf(windows []any) []any {
	out := []any{}
	seen := map[string]bool{}
	for _, w := range ingest(windows) {
		name, pid := w["app_name"].(string), w["pid"].(int)
		key := name + "\x00" + strconv.Itoa(pid)
		if name != "" && !seen[key] {
			seen[key] = true
			out = append(out, map[string]any{"name": name, "pid": pid})
		}
	}
	return out
}
