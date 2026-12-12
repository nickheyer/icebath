package apps

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
)

// decoded parses a JSON document into the generic value a manifest decode hands Parse.
func decoded(t *testing.T, text string) any {
	t.Helper()
	var out any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decoding %s: %v", text, err)
	}
	return out
}

// app returns an app block for this operating system whose one path location is file.
func app(t *testing.T, file, extra string) any {
	t.Helper()
	location, _ := json.Marshal(file)
	return decoded(t, `{"`+runtime.GOOS+`": {"presence": "executable", "location": `+string(location)+extra+`}}`)
}

// TestParseRefusesUnsafeDeclarations verifies that Parse refuses the declarations a package could misuse: a relative or URL location,
// a .. segment, an endpoint path that moves the address, a minimum version without a version source, and liveness on its own.
func TestParseRefusesUnsafeDeclarations(t *testing.T) {
	for name, c := range map[string]struct{ app, requires, liveness string }{
		"relative location":   {app: `{"linux": {"presence": "executable", "location": "bin/tool"}}`},
		"parent segment":      {app: `{"linux": {"presence": "executable", "location": "/opt/../etc/tool"}}`},
		"url location":        {app: `{"linux": {"presence": "executable", "location": "file:///opt/tool"}}`},
		"unknown system":      {app: `{"plan9": {"presence": "executable", "location": "/bin/tool"}}`},
		"bundle off macOS":    {app: `{"linux": {"presence": "executable", "location": {"kind": "app_bundle", "name": "Tool.app"}}}`},
		"endpoint userinfo":   {app: `{"linux": {"presence": "executable", "location": "/bin/tool", "liveness": {"endpoint_path": "@evil.test/"}}}`},
		"version without app": {requires: `{"min_version": "1.2"}`},
		"unversioned minimum": {app: `{"darwin": {"presence": "bundle", "location": "/Applications/Tool.app"}}`,
			requires: `{"app": true, "min_version": "1.2"}`},
		"unknown gpu":     {requires: `{"gpu": "quantum"}`},
		"liveness alone":  {liveness: `{"kind": "static"}`},
		"liveness fields": {requires: `{"gpu": "nvidia"}`, liveness: `{"kind": "server_json", "path": "/run/tool.json", "fields": {"host": "h"}}`},
	} {
		var app, requires, liveness any
		if c.app != "" {
			app = decoded(t, c.app)
		}
		if c.requires != "" {
			requires = decoded(t, c.requires)
		}
		if c.liveness != "" {
			liveness = decoded(t, c.liveness)
		}
		if _, err := Parse("srv", app, requires, liveness); err == nil {
			t.Errorf("%s: Parse() accepted the declaration", name)
		}
	}
}

// TestAvailabilityFindsTheApplication verifies that an application at its declared path is available, a missing one is reported missing
// with the sentence that says to install it, and an operating system the server declares nothing for is unsupported.
func TestAvailabilityFindsTheApplication(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(file, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	needs := decoded(t, `{"app": true}`)
	d, err := Parse("srv", app(t, file, ""), needs, nil)
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}
	if got := d.Availability(); got.State != Available || got.Path != file {
		t.Errorf("Availability() = %+v, want available at %s", got, file)
	}
	gone, err := Parse("srv", app(t, file+"-gone", ""), needs, nil)
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}
	st := gone.Status()
	if st.State != Missing || gone.Describe("Tool", st) != "Tool is not installed. Install Tool, then try again." {
		t.Errorf("Status() = %+v, sentence %q", st, gone.Describe("Tool", st))
	}
	other := "linux"
	if runtime.GOOS == "linux" {
		other = "darwin"
	}
	elsewhere, err := Parse("srv", decoded(t, `{"`+other+`": {"presence": "executable", "location": "/opt/tool"}}`), needs, nil)
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}
	if got := elsewhere.Availability(); got.State != UnsupportedOS {
		t.Errorf("Availability() = %+v, want unsupported_os", got)
	}
}

// TestRunningApplicationNamesItsEndpoint verifies that a server_json runtime file naming a live process and a loopback address gives the
// endpoint and token, that a dead process reads as not running, and that an address off loopback is refused.
func TestRunningApplicationNamesItsEndpoint(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "tool")
	if err := os.WriteFile(file, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	runtimeFile := filepath.Join(dir, "server.json")
	write := func(pid int, address string) {
		data, _ := json.Marshal(map[string]any{"pid": pid, "http": address, "token": "token-a"})
		if err := os.WriteFile(runtimeFile, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path, _ := json.Marshal(runtimeFile)
	d, err := Parse("srv", app(t, file, `, "liveness": {"endpoint_path": "/mcp/v1"}`), decoded(t, `{"app": true}`),
		decoded(t, `{"kind": "server_json", "path": `+string(path)+`}`))
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}
	write(os.Getpid(), "http://127.0.0.1:43210")
	if st := d.Status(); st.State != "" || st.Endpoint != (Endpoint{URL: "http://127.0.0.1:43210/mcp/v1", Token: "token-a"}) {
		t.Errorf("Status() = %+v, want the loopback endpoint", st)
	}
	write(os.Getpid(), "http://evil.test:43210")
	if st := d.Status(); st.State != EndpointUnavailable {
		t.Errorf("Status() with a remote address = %+v, want endpoint_unavailable", st)
	}
	write(0, "http://127.0.0.1:43210")
	if st := d.Status(); st.State != NotRunning || d.Describe("Tool", st) != "Tool is not running. Start Tool, then try again." {
		t.Errorf("Status() without a process = %+v", st)
	}
	if state, sentence := d.Presence("Tool"); state != PresenceNotRunning || sentence != "Tool is not running" {
		t.Errorf("Presence() = %q, %q", state, sentence)
	}

	// Per-OS app liveness works without a top-level liveness block, including custom field names.
	perOS, err := Parse("srv", app(t, file, `, "liveness": {"kind": "server_json", "path": `+string(path)+`, "endpoint_path": "/v2", "pid_key": "proc", "url_key": "addr", "token_key": "auth"}`),
		decoded(t, `{"app": true}`), nil)
	if err != nil {
		t.Fatalf("Parse() with per-OS liveness failed: %v", err)
	}
	custom, _ := json.Marshal(map[string]any{"proc": os.Getpid(), "addr": "http://127.0.0.1:43211", "auth": "token-b"})
	if err := os.WriteFile(runtimeFile, custom, 0o600); err != nil {
		t.Fatal(err)
	}
	if st := perOS.Status(); st.State != "" || st.Endpoint != (Endpoint{URL: "http://127.0.0.1:43211/v2", Token: "token-b"}) {
		t.Errorf("per-OS Status() = %+v, want custom loopback endpoint", st)
	}
	if state, _ := perOS.Presence("Tool"); state != PresencePresent {
		t.Errorf("per-OS Presence() = %q, want %q", state, PresencePresent)
	}
}

// TestLoopbackEndpointKeepsTheToken verifies that a joined endpoint stays on the loopback host and port the runtime file names.
func TestLoopbackEndpointKeepsTheToken(t *testing.T) {
	for address, ok := range map[string]bool{"http://127.0.0.1:9": true, "http://[::1]:9": true, "http://localhost:9": true,
		"https://127.0.0.1:9": false, "http://user@127.0.0.1:9": false, "http://127.0.0.1": false, "http://10.0.0.1:9": false} {
		if _, got := loopbackEndpoint(address, "/mcp"); got != ok {
			t.Errorf("loopbackEndpoint(%q) = %v, want %v", address, got, ok)
		}
	}
}

// TestAtLeastComparesNumbers verifies the version comparison: number by number, a missing number counting as 0, any other shape failing.
func TestAtLeastComparesNumbers(t *testing.T) {
	for _, c := range []struct {
		found, minimum string
		want           bool
	}{{"4.2", "4.2.0", true}, {"4.10", "4.9", true}, {"4.1.9", "4.2", false}, {"5", "4.99", true}, {"4.2-beta", "4.2", false}} {
		if got := AtLeast(c.found, c.minimum); got != c.want {
			t.Errorf("AtLeast(%q, %q) = %v, want %v", c.found, c.minimum, got, c.want)
		}
	}
}

// TestPropertyListsNameTheVersion verifies that the version is read from an XML Info.plist, past a nested dictionary, and from a binary
// one.
func TestPropertyListsNameTheVersion(t *testing.T) {
	xmlList := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Nested</key><dict><key>CFBundleShortVersionString</key>` +
		`<string>9.9</string></dict><key>CFBundleShortVersionString</key><string>4.2.1</string></dict></plist>`
	if got := xmlStrings([]byte(xmlList))["CFBundleShortVersionString"]; got != "4.2.1" {
		t.Errorf("xmlStrings() version = %q, want 4.2.1", got)
	}
	if got := binaryStrings(binaryList("CFBundleVersion", "17.0")); got["CFBundleVersion"] != "17.0" {
		t.Errorf("binaryStrings() = %v, want CFBundleVersion 17.0", got)
	}
	if got := binaryStrings([]byte("bplist00")); len(got) != 0 {
		t.Errorf("binaryStrings() of a truncated list = %v", got)
	}
	if got := strings.TrimSpace(binaryStrings(binaryList("CFBundleShortVersionString", "é"))["CFBundleShortVersionString"]); got != "é" {
		t.Errorf("binaryStrings() of UTF-16 text = %q", got)
	}
}

// binaryList builds a binary property list holding one dictionary of one string pair, the value stored as UTF-16 when it is not ASCII.
func binaryList(key, value string) []byte {
	// counted writes an object marker of kind holding n, with n in a following integer object once it does not fit the marker.
	counted := func(data []byte, kind byte, n int) []byte {
		if n < 15 {
			return append(data, kind<<4|byte(n))
		}
		return append(data, kind<<4|0x0f, 0x10, byte(n))
	}
	data := []byte("bplist00")
	offsets := []int{len(data)}
	data = append(data, 0xD1, 1, 2)
	offsets = append(offsets, len(data))
	data = counted(data, 0x5, len(key))
	data = append(data, key...)
	offsets = append(offsets, len(data))
	if !strings.ContainsFunc(value, func(r rune) bool { return r >= 0x80 }) {
		data = counted(data, 0x5, len(value))
		data = append(data, value...)
	} else {
		units := utf16.Encode([]rune(value))
		data = counted(data, 0x6, len(units))
		for _, unit := range units {
			data = binary.BigEndian.AppendUint16(data, unit)
		}
	}
	table := len(data)
	for _, at := range offsets {
		data = append(data, byte(at))
	}
	trailer := make([]byte, 32)
	trailer[6], trailer[7] = 1, 1
	binary.BigEndian.PutUint64(trailer[8:], uint64(len(offsets)))
	binary.BigEndian.PutUint64(trailer[16:], 0)
	binary.BigEndian.PutUint64(trailer[24:], uint64(table))
	return append(data, trailer...)
}
