package install

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// encodeUTF16LE encodes text with a UTF-16LE byte order mark, matching Windows wide launcher files.
func encodeUTF16LE(text string) []byte {
	units := utf16.Encode([]rune(text))
	out := make([]byte, 2, 2+2*len(units))
	out[0], out[1] = 0xff, 0xfe
	for _, unit := range units {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return out
}

func TestDefinitionHomesPreservesSpacesAndFollowsLaunchers(t *testing.T) {
	for _, c := range []struct {
		name, text, home string
		want             []string
	}{
		{
			name: "launchd plist with spaces and XML entities",
			text: "<dict>\n\t<key>ICEBATH_HOME</key>\n\t<string>/Users/nick/Nick&#39;s Mac/Library/Application Support/icebath</string>\n</dict>\n",
			want: []string{"/Users/nick/Nick's Mac/Library/Application Support/icebath"},
		},
		{
			name: "launchd plist tilde path with spaces",
			text: "<dict><key>ICEBATH_HOME</key><string>~/Library/Application Support/icebath</string></dict>",
			want: []string{"~/Library/Application Support/icebath"},
		},
		{
			name: "systemd double-quoted assignment with spaces and percent",
			text: "[Service]\nEnvironment=\"ICEBATH_HOME=/home/nick/My Settings/icebath%%2\" \"PATH=/usr/bin\"\n",
			home: "/home/nick",
			want: []string{"/home/nick/My Settings/icebath%2"},
		},
		{
			name: "systemd value-quoted and escaped assignment",
			text: "[Service]\nEnvironment=FOO=1 ICEBATH_HOME=\"/home/nick/Application Support/icebath\"\n" +
				"Environment=ICEBATH_HOME=%h/Second\\sFolder/icebath\n",
			home: "/home/nick",
			want: []string{"/home/nick/Application Support/icebath", "/home/nick/Second Folder/icebath"},
		},
		{
			name: "runit single-quoted export with spaces and apostrophe",
			text: "#!/bin/sh\nexport ICEBATH_HOME='/home/nick/Nick'\\''s Settings/icebath'\nexec '/usr/bin/icebath' server\n",
			want: []string{"/home/nick/Nick's Settings/icebath"},
		},
		{
			name: "Windows VBScript and batch definitions with spaces",
			text: "env(\"ICEBATH_HOME\") = \"C:\\Users\\Nick Heyer\\AppData\\Roaming\\icebath\"\r\n" +
				"set \"ICEBATH_HOME=D:\\Program Data\\icebath\"\r\n",
			want: []string{`C:\Users\Nick Heyer\AppData\Roaming\icebath`, `D:\Program Data\icebath`},
		},
	} {
		got, _, _ := definitionHomes(c.text, c.home)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: definitionHomes() = %q, want %q", c.name, got, c.want)
		}
	}

	temp := t.TempDir()
	launcherPath := filepath.Join(temp, "With Spaces", "service", "server.vbs")
	if err := os.MkdirAll(filepath.Dir(launcherPath), 0o700); err != nil {
		t.Fatal(err)
	}
	wantHome := filepath.Join(temp, "With Spaces")
	vbs := "Option Explicit\r\nSet env = shell.Environment(\"PROCESS\")\r\nenv(\"ICEBATH_HOME\") = \"" + wantHome + "\"\r\n"
	if err := os.WriteFile(launcherPath, encodeUTF16LE(vbs), 0o600); err != nil {
		t.Fatal(err)
	}
	startupPath := filepath.Join(temp, "icebath (nick).vbs")
	startup := "If Not files.FileExists(\"" + launcherPath + "\") Then WScript.Quit 0\r\n" +
		"shell.Run \"\"\"C:\\Windows\\System32\\wscript.exe\"\" //B //Nologo \"\"" + launcherPath + "\"\" startup\", 0, False\r\n"
	if err := os.WriteFile(startupPath, encodeUTF16LE(startup), 0o600); err != nil {
		t.Fatal(err)
	}
	got := homesFromDefinitionFile(startupPath, temp, nil, false, true)
	if !slices.Equal(got, []string{wantHome}) {
		t.Errorf("homesFromDefinitionFile(UTF-16LE startup -> launcher) = %q, want [%q]", got, wantHome)
	}
}

func TestServiceHomesReadsXDGConfigHomeUnits(t *testing.T) {
	temp := t.TempDir()
	homeDir := filepath.Join(temp, "home")
	xdgConfig := filepath.Join(temp, "xdg config")
	dataRoot := filepath.Join(temp, "Custom Data Folder", "icebath")
	profileDir := filepath.Join(dataRoot, "profiles", "default")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, ".env"), []byte("EXAMPLE_KEY=present\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unitDir := filepath.Join(xdgConfig, "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	escapedRoot := strings.ReplaceAll(strings.ReplaceAll(dataRoot, `\`, `\\`), "%", "%%")
	unitText := "[Service]\nEnvironment=\"ICEBATH_HOME=" + escapedRoot + "\"\nExecStart=/usr/local/bin/icebath server\n"
	if err := os.WriteFile(filepath.Join(unitDir, "icebath-custom.service"), []byte(unitText), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("APPDATA", filepath.Join(homeDir, "AppData", "Roaming"))
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("ICEBATH_HOME", "")

	got := serviceHomes(nil)
	if !slices.Contains(got, dataRoot) {
		t.Fatalf("serviceHomes() = %q, expected %q from XDG_CONFIG_HOME", got, dataRoot)
	}
	finding, used := Used()
	if !used || finding.Evidence != UsedKey {
		t.Fatalf("Used() = (%+v, %v), want (%s, true)", finding, used, UsedKey)
	}
}
