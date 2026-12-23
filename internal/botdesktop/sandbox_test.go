package botdesktop

import (
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// Verify two profiles of one computer, and a profile of another computer, using one SSH-shaped sandbox keep the desktop's browser profile
// and state in folders of their own, none inside another's and none under the folder of an icebath installed on the machine, and that the
// folder holding desktop states belongs to one account, so a profile using another account on the machine makes its own.
func TestEachProfileKeepsItsOwnDesktopFoldersOnASharedSandbox(t *testing.T) {
	here, there := config.New(filepath.Join(t.TempDir(), "here")), config.New(filepath.Join(t.TempDir(), "there"))
	t.Cleanup(func() {
		here.Close()
		there.Close()
	})
	shared := terminal.Backend{Name: "ssh", Remote: true, Streams: true, Home: "~/.icebath-remote",
		HomeFor: func(cfg *config.Config) string { return terminal.ProfileFolder("~/.icebath-remote", cfg) }}
	kinds := map[string]map[string]string{"browser profile": {}, "browser profile outside the sandbox folder": {}, "desktop state": {}}
	for who, cfg := range map[string]*config.Config{"default": here.In("default"), "work": here.In("work"),
		"default elsewhere": there.In("default")} {
		tag := terminal.ProfileTag(cfg)
		own, fallback := browserFolders(shared.ProfileHome(cfg), "/home/u/", cfg)
		if want := "/home/u/.icebath-remote/" + tag + "/bot-desktop/browser-profile"; own != want {
			t.Errorf("%s keeps its browser profile in %q, want %q", who, own, want)
		}
		if want := "/home/u/.icebath-desktop/" + tag + "/browser-profile"; fallback != want {
			t.Errorf("%s keeps its browser profile outside the sandbox folder in %q, want %q", who, fallback, want)
		}
		state := stateIn("/tmp/", "/home/u", cfg)
		if parent, name := path.Split(state); name != tag || parent != path.Dir(stateIn("/tmp", "/home/u", here.In("other")))+"/" ||
			!strings.HasPrefix(parent, "/tmp/icebath-bot-desktop-") {
			t.Errorf("%s keeps its desktop state in %q, want a folder named %s in the folder of the account's desktop states", who, state, tag)
		}
		if elsewhere := stateIn("/tmp", "/home/v", cfg); path.Dir(elsewhere) == path.Dir(state) {
			t.Errorf("%s keeps its desktop state for two accounts on the machine in one account's folder %q", who, path.Dir(state))
		}
		for kind, folder := range map[string]string{"browser profile": own, "browser profile outside the sandbox folder": fallback,
			"desktop state": state} {
			if strings.HasPrefix(folder, "/home/u/.icebath/") {
				t.Errorf("%s keeps its %s in %q, inside the folder of an icebath installed on the machine", who, kind, folder)
			}
			kinds[kind][who] = folder
		}
	}
	for kind, folders := range kinds {
		for a, first := range folders {
			for b, second := range folders {
				if a != b && (first == second || strings.HasPrefix(second, first+"/")) {
					t.Errorf("the %s of %s at %q holds the one of %s at %q", kind, a, first, b, second)
				}
			}
		}
	}
}

// Verify a sandbox folder declared as an absolute path holds the browser profile as written, a folder neither absolute nor under ~/
// leaves only the folder in the desktop user's home, a long profile name keeps the desktop's socket path short and its state folder its
// own, and the launcher gets a range of displays rather than one display every desktop on the machine would share.
func TestTheDesktopPlacesItsFoldersAndDisplayForAnyProfile(t *testing.T) {
	here := config.New(filepath.Join(t.TempDir(), "here"))
	t.Cleanup(func() { here.Close() })
	cfg := here.In("default")
	if own, _ := browserFolders("/root/.icebath/", "/home/pn", cfg); own != "/root/.icebath/bot-desktop/browser-profile" {
		t.Errorf("an absolute sandbox folder holds the browser profile at %q, want /root/.icebath/bot-desktop/browser-profile", own)
	}
	if own, _ := browserFolders("~", "/home/pn", cfg); own != "/home/pn/bot-desktop/browser-profile" {
		t.Errorf("a sandbox folder that is the whole home holds the browser profile at %q, want /home/pn/bot-desktop/browser-profile", own)
	}
	for _, folder := range []string{"", "~other/.icebath", "relative/.icebath"} {
		own, fallback := browserFolders(folder, "/home/pn", cfg)
		if want := "/home/pn/.icebath-desktop/" + terminal.ProfileTag(cfg) + "/browser-profile"; own != "" || fallback != want {
			t.Errorf("sandbox folder %q gives browser profiles %q and %q, want only %q", folder, own, fallback, want)
		}
	}

	long, longer := here.In(strings.Repeat("a", 100)), here.In(strings.Repeat("a", 101))
	first, second := stateIn("/tmp", "/home/pn", long), stateIn("/tmp", "/home/pn", longer)
	if first == second {
		t.Errorf("two profiles with long names share the desktop state folder %q", first)
	}
	for profile, state := range map[*config.Config]string{long: first, longer: second} {
		tag := terminal.ProfileTag(profile)
		if name := path.Base(state); len(state+"/rfb.sock") > 107 || !strings.HasPrefix(name, "aaaa") ||
			!strings.HasSuffix(name, tag[len(tag)-13:]) || len(name) != stateTag {
			t.Errorf("a profile with a long name keeps its desktop state in %q", state)
		}
	}

	vars := sandboxVars(cfg, "/tmp/icebath-bot-desktop/x", "1440x900", "", "")
	if vars["ICEBATH_BD_DISPLAY_NUM"] != strconv.Itoa(displayMin) || vars["ICEBATH_BD_DISPLAY_MAX"] != strconv.Itoa(displayMax) {
		t.Errorf("the launcher takes a display from :%s to :%s, want :%d to :%d", vars["ICEBATH_BD_DISPLAY_NUM"],
			vars["ICEBATH_BD_DISPLAY_MAX"], displayMin, displayMax)
	}
	for name, want := range map[string]string{"ICEBATH_BD_PROFILE": "default", "ICEBATH_BD_SOCKET": "/tmp/icebath-bot-desktop/x/rfb.sock",
		"ICEBATH_BD_XAUTH": "/tmp/icebath-bot-desktop/x/Xauthority", "ICEBATH_BD_ENV_FILE": "/tmp/icebath-bot-desktop/x/env",
		"ICEBATH_BD_CONFIG_HOME": "/tmp/icebath-bot-desktop/x/xdg"} {
		if vars[name] != want {
			t.Errorf("the launcher gets %s=%q, want %q", name, vars[name], want)
		}
	}
}
