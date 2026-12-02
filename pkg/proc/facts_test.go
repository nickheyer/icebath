package proc

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Each system's reading of the battery and the graphics on the outputs alpha's tests feed its readers, and the categories of a battery
func TestTheFactsOfTheComputerReadAsEverySystemWritesThem(t *testing.T) {
	t.Run("power supplies of Linux", func(t *testing.T) {
		root := t.TempDir()
		write := func(rel, body string) {
			t.Helper()
			path := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if _, ok := powerSupplies(root); ok {
			t.Fatal("a tree without batteries must read as no battery")
		}
		// Alpha's tree: a second battery beside the first, which alpha leaves out and this reads with it, their energy summed
		write("BAT1/energy_now", "10\n")
		write("BAT1/energy_full", "100\n")
		write("BAT0/energy_now", "41000\n")
		write("BAT0/energy_full", "50000\n")
		write("BAT0/status", "Discharging\n")
		b, ok := powerSupplies(root)
		if !ok || b.Percent != 82 || !b.Draining || b.Plugged || b.Cells != 2 {
			t.Fatalf("two batteries read %+v ok %v", b, ok)
		}
		write("AC/online", "1\n")
		if b, _ := powerSupplies(root); !b.Plugged || b.Draining {
			t.Fatalf("the AC line must win over the battery's status: %+v", b)
		}
		if err := os.Remove(filepath.Join(root, "BAT0", "energy_full")); err != nil {
			t.Fatal(err)
		}
		write("BAT0/capacity", "77\n")
		if b, ok := powerSupplies(root); !ok || b.Percent != 44 {
			t.Fatalf("a capacity beside a counted battery must read as their mean, 77 and 10 as 44: %+v ok %v", b, ok)
		}
		// A mouse's battery, scoped to its device, and a battery the kernel says is absent are left out
		write("hidpp_battery_0/type", "Battery\n")
		write("hidpp_battery_0/scope", "Device\n")
		write("hidpp_battery_0/capacity", "3\n")
		write("BAT2/type", "Battery\n")
		write("BAT2/present", "0\n")
		if b, _ := powerSupplies(root); b.Cells != 2 || b.Percent != 44 {
			t.Fatalf("a peripheral's or an absent battery was taken: %+v", b)
		}

		one := t.TempDir()
		root = one
		write("BAT0/type", "Battery\n")
		write("BAT0/energy_now", "30000000\n")
		write("BAT0/energy_full", "60000000\n")
		write("BAT0/power_now", "10000000\n")
		write("BAT0/status", "Unknown\n")
		write("ADP1/type", "Mains\n")
		write("ADP1/online", "0\n")
		b, ok = settled(powerSupplies(one))
		if !ok || b.Percent != 50 || !b.Draining || b.Left != 3*time.Hour || b.Category() != BatteryWarn {
			t.Fatalf("a battery off the wall read %+v ok %v", b, ok)
		}
		write("ADP1/online", "1\n")
		write("BAT0/status", "Charging\n")
		b, _ = settled(powerSupplies(one))
		if !b.Plugged || !b.Charging || b.Left != 0 {
			t.Fatalf("a battery charging on the wall read %+v", b)
		}
		if !profileSaves("low-power\n") || profileSaves("balanced") || profileSaves("") {
			t.Fatal("only the low-power platform profile saves power")
		}
	})

	t.Run("ACPI sysctls of FreeBSD", func(t *testing.T) {
		if b, ok := acpiBattery(76, 95, 1, 1, 0); !ok || b.Percent != 76 || !b.Draining || b.Left != 95*time.Minute || b.Cells != 1 {
			t.Fatalf("draining read %+v ok %v", b, ok)
		}
		if b, ok := acpiBattery(100, -1, 2, 2, 1); !ok || !b.Plugged || !b.Charging || b.Cells != 2 || b.Left != 0 {
			t.Fatalf("charging read %+v ok %v", b, ok)
		}
		if b, ok := acpiBattery(40, 30, 1, -1, -1); !ok || !b.Draining {
			t.Fatalf("a state without the AC line read %+v ok %v", b, ok)
		}
		if _, ok := acpiBattery(-1, -1, -1, -1, -1); ok {
			t.Fatal("no sysctl must read as no battery")
		}
		if _, ok := acpiBattery(50, -1, 0, 0, 1); ok {
			t.Fatal("no battery units must read as no battery")
		}
	})

	t.Run("GetSystemPowerStatus of Windows", func(t *testing.T) {
		if b, ok := systemPower(1, 8, 64, 0, 0xFFFFFFFF); !ok || !b.Plugged || !b.Charging || b.Percent != 64 || b.Left != 0 {
			t.Fatalf("charging read %+v ok %v", b, ok)
		}
		if b, ok := systemPower(0, 0, 30, 1, 5400); !ok || !b.Draining || !b.Saver || b.Left != 90*time.Minute || b.Percent != 30 {
			t.Fatalf("draining in battery saver read %+v ok %v", b, ok)
		}
		if b, ok := systemPower(255, 0, 255, 0, 0xFFFFFFFF); !ok || b.Percent != -1 || b.Plugged || b.Draining {
			t.Fatalf("nothing known read %+v ok %v", b, ok)
		}
		if _, ok := systemPower(1, 128, 255, 0, 0xFFFFFFFF); ok {
			t.Fatal("the flag of no battery must read as none")
		}
		if _, ok := systemPower(255, 255, 255, 0, 0xFFFFFFFF); ok {
			t.Fatal("an unknown flag must read as none, as alpha reads it")
		}
	})

	t.Run("pmset and IOKit of macOS", func(t *testing.T) {
		// Lines as pmset.m prints them: " -" name " (id=N)" tab "N%; " state "; H:MM remaining" or "; (no estimate)", " present: true"
		b, ok := pmsetBattery("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=4653155)\t87%; discharging; 5:12 remaining present: true\n")
		if !ok || b.Percent != 87 || !b.Draining || b.Left != 5*time.Hour+12*time.Minute || b.Cells != 1 || b.Charging {
			t.Fatalf("draining read %+v ok %v", b, ok)
		}
		b, ok = pmsetBattery("Now drawing from 'AC Power'\n -InternalBattery-0 (id=4653155)\t45%; charging; 1:20 remaining present: true\n")
		if !ok || b.Percent != 45 || !b.Plugged || !b.Charging {
			t.Fatalf("charging read %+v ok %v", b, ok)
		}
		b, ok = pmsetBattery("Now drawing from 'AC Power'\n -InternalBattery-0 (id=4653155)\t80%; AC attached; not charging present: true\n")
		if !ok || b.Percent != 80 || !b.Plugged || b.Charging || b.Left != 0 {
			t.Fatalf("held read %+v ok %v", b, ok)
		}
		b, ok = pmsetBattery("Now drawing from 'AC Power'\n -InternalBattery-0 (id=4653155)\t99%; finishing charge; 0:05 remaining present: true\n")
		if !ok || !b.Charging || !b.Plugged {
			t.Fatalf("finishing read %+v ok %v", b, ok)
		}
		b, ok = pmsetBattery("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=4653155)\tdischarging; (no estimate)\n")
		if !ok || b.Percent != -1 || !b.Draining || b.Left != 0 {
			t.Fatalf("a battery without its charge must read the charge as not known: %+v ok %v", b, ok)
		}
		b, ok = pmsetBattery("Now drawing from 'Battery Power'\n -Battery 1 (id=7)\t62%; discharging; 2:01 remaining present: true\n")
		if !ok || b.Percent != 62 || b.Left != 2*time.Hour+time.Minute {
			t.Fatalf("a battery of another name read %+v ok %v", b, ok)
		}
		if _, ok := pmsetBattery("Now drawing from 'UPS Power'\n -Smart-UPS 1500 (id=9)\t100%; charged present: true\n"); ok {
			t.Fatal("a UPS feeding a Mac with no battery of its own must read as none")
		}
		if _, ok := pmsetBattery("Now drawing from 'AC Power'\n"); ok {
			t.Fatal("a Mac without a battery must read as none")
		}
		for text, want := range map[string][2]bool{"System-wide power settings:\nCurrently in use:\n lowpowermode         1\n": {true, true},
			" lowpowermode         0\n": {false, true}, " powermode            1\n": {true, true}, " powermode            2\n": {false, true},
			" sleep                1\n": {false, false}, "": {false, false}} {
			if saves, told := pmsetSaves(text); saves != want[0] || told != want[1] {
				t.Fatalf("%q read as saving %v, told %v", text, saves, told)
			}
		}
		xml := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Current Capacity</key>
	<integer>73</integer>
	<key>Is Charging</key>
	<false/>
	<key>Is Present</key>
	<true/>
	<key>Max Capacity</key>
	<integer>100</integer>
	<key>Name</key>
	<string>InternalBattery-0</string>
	<key>Power Source State</key>
	<string>Battery Power</string>
	<key>Time to Empty</key>
	<integer>254</integer>
	<key>Type</key>
	<string>InternalBattery</string>
	<key>BatteryHealthCondition</key>
	<dict><key>Permanent</key><false/></dict>
</dict>
</plist>
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
	<key>Type</key>
	<string>UPS</string>
	<key>Current Capacity</key>
	<integer>100</integer>
</dict>
</plist>
`
		if b, has, read := pmsetSources(xml); !read || !has || b.Percent != 73 || !b.Draining || b.Left != 254*time.Minute || b.Cells != 1 {
			t.Fatalf("pmset's property lists read %+v has %v read %v", b, has, read)
		}
		if _, has, read := pmsetSources("No power source info available\n"); has || read {
			t.Fatal("text that holds no property list must send the reading on to pmset -g batt")
		}
		if b, ok := powerSource(87, 100, "Battery Power", false, 312, true); !ok || b.Percent != 87 || !b.Draining || b.Left != 312*time.Minute {
			t.Fatalf("Apple silicon's percent read %+v ok %v", b, ok)
		}
		if b, ok := powerSource(4000, 5000, "AC Power", true, -1, true); !ok || b.Percent != 80 || !b.Plugged || !b.Charging || b.Left != 0 {
			t.Fatalf("an Intel Mac's capacities read %+v ok %v", b, ok)
		}
		if _, ok := powerSource(50, 100, "Battery Power", false, 10, false); ok {
			t.Fatal("a battery that is not present must read as none")
		}
	})

	t.Run("categories", func(t *testing.T) {
		for _, c := range []struct {
			percent int
			plugged bool
			want    string
		}{{100, false, BatteryGood}, {51, false, BatteryGood}, {50, false, BatteryWarn}, {21, false, BatteryWarn}, {20, false, BatteryBad},
			{11, false, BatteryBad}, {10, false, BatteryCritical}, {1, false, BatteryCritical}, {5, true, BatteryGood}} {
			if got := (Battery{Percent: c.percent, Plugged: c.plugged}).Category(); got != c.want {
				t.Fatalf("%d%% plugged %v gave %q, want %q", c.percent, c.plugged, got, c.want)
			}
		}
		if none, has := settled(Battery{Percent: 0}, false); has || none.Category() != BatteryDim {
			t.Fatalf("no battery must be dim: %+v", none)
		}
		if (Battery{Percent: -1, Plugged: true}).Category() != BatteryDim {
			t.Fatal("a charge not known must be dim")
		}
	})

	t.Run("nvidia-smi and the CUDA driver", func(t *testing.T) {
		system := Memory{Total: 64 << 30, Available: 22 << 30}
		never := func() (bool, bool) {
			t.Fatal("the CUDA driver was asked where the PCI id settles it")
			return false, false
		}
		rows := nvidiaRows([]byte("32704, 31423, NVIDIA RTX Spark N1X (5120-core Blackwell RTX GPU), 0x2E0310DE, 2048, 7\n"), system, never)
		if len(rows) != 1 || rows[0].Name != "NVIDIA RTX Spark N1X (5120-core Blackwell RTX GPU)" || rows[0].Device != "2e03" || !rows[0].Shared ||
			rows[0].Memory != 32704<<20 || rows[0].Free != 31423<<20 || rows[0].Busy != 7 || rows[0].Vendor != NVIDIA {
			t.Fatalf("alpha's N1X row read %+v", rows)
		}
		for _, c := range []struct {
			pci, device string
			shared      bool
		}{{"0x2E0010DE", "2e00", true}, {"0x2e0310de", "2e03", true}, {"0x2E0610DE", "2e06", true}, {"0x2E1310DE", "2e13", true},
			{"0x2E2A10DE", "2e2a", true}, {"0x2E3F10DE", "2e3f", true}, {"0x2DFF10DE", "2dff", false}, {"0x2E4010DE", "2e40", false},
			{"0x2E8610DE", "2e86", false}, {"0x2E031002", "2e03", false}, {"0x00000000", "0000", false}} {
			rows := nvidiaRows([]byte(`32704, 31423, "Renamed, GPU", `+c.pci+", 2048, 7\n"), system, never)
			if len(rows) != 1 || rows[0].Name != "Renamed, GPU" || rows[0].Device != c.device || rows[0].Shared != c.shared {
				t.Fatalf("%s read %+v", c.pci, rows)
			}
		}
		for _, untold := range []string{"-0x2E0310DE", "0x12E0310DE", "N/A", "[Not Supported]", "malformed", "0x2E0310DE00"} {
			asked := 0
			for _, integrated := range []bool{false, true} {
				driver := func() (bool, bool) { asked++; return integrated, true }
				rows := nvidiaRows([]byte("32704, 31423, NVIDIA RTX Spark N1X, "+untold+", 2048, 7\n32704, 31423, NVIDIA RTX Spark N1X, "+untold+
					", 2048, 7\n"), system, driver)
				if len(rows) != 2 || rows[0].Device != "" || rows[0].Shared != integrated || rows[1].Shared != integrated || rows[0].Memory != 32704<<20 {
					t.Fatalf("%s, integrated %v, read %+v", untold, integrated, rows)
				}
			}
			if asked != 2 {
				t.Fatalf("%s: the CUDA driver was asked %d times for two readings of two rows", untold, asked)
			}
		}
		rows = nvidiaRows([]byte("24564, 23000, NVIDIA GeForce RTX 4090, 0x268410DE, 1564, 12, 580.65.06\n[N/A], [N/A], NVIDIA GB10, "+
			"0x2E1210DE, [N/A], [N/A], 580.95.05\n1, 2, 3, 4, 5\n"), system, never)
		if len(rows) != 2 || rows[0].Driver != "580.65.06" || rows[0].Shared || rows[0].Free != 23000<<20 || rows[0].Busy != 12 ||
			!rows[1].Shared || rows[1].Memory != system.Total || rows[1].Free != system.Available || rows[1].Busy != -1 || rows[1].Driver != "580.95.05" {
			t.Fatalf("rows with the driver read %+v", rows)
		}
		for code, want := range map[int]string{13000: "13.0", 12040: "12.4", 9020: "9.2"} {
			if got, ok := cudaOf(code); !ok || got != want {
				t.Fatalf("%d read as %q", code, got)
			}
		}
		if _, ok := cudaOf(0); ok {
			t.Fatal("no version must read as none")
		}
		if got := nvidiaModuleVersion("NVRM version: NVIDIA UNIX x86_64 Kernel Module  550.54.14  Thu Feb 22 01:44:30 UTC 2024\nGCC version:  gcc\n"); got != "550.54.14" {
			t.Fatalf("the module's version read %q", got)
		}
		if got := nvidiaModuleVersion("NVRM version: NVIDIA UNIX Open Kernel Module for x86_64  580.65.06  Release Build  (dvs-builder@U16)\n"); got != "580.65.06" {
			t.Fatalf("the open module's version read %q", got)
		}
		if got := nvidiaModuleVersion("NVRM version: NVIDIA UNIX aarch64 Kernel Module  Release Build  590.48.01  (builder)\n"); got != "590.48.01" {
			t.Fatalf("a version further along the line read %q", got)
		}
		if got := nvidiaModuleVersion("NVRM version: NVIDIA UNIX x86_64 Kernel Module  [...]\n"); got != "" {
			t.Fatalf("a line with no version must read as none, not %q", got)
		}
	})

	t.Run("display class of Windows and PCI vendors", func(t *testing.T) {
		adapters := displayAdapters([]displayRow{{Key: "0000", Matching: `PCI\VEN_10DE&DEV_2E03&SUBSYS`, Description: "NVIDIA N1X",
			Version: "32.0.15.8097", Provider: "NVIDIA"}, {Key: "0001", Description: "Basic"}, {Key: "Properties", Description: "x"},
			{Key: "0002", Matching: `ROOT\DISPLAY`, Description: "Remote"}})
		if len(adapters) != 2 || adapters[0].Vendor != NVIDIA || adapters[0].Device != "2e03" || adapters[0].Driver != "32.0.15.8097" ||
			adapters[0].DriverTitle() != "NVIDIA 32.0.15.8097" || adapters[1].Vendor != "" || adapters[1].Device != "" || adapters[1].Name != "Basic" {
			t.Fatalf("alpha's rows read %+v", adapters)
		}
		for id, want := range map[string]string{"0x8086": Intel, "10DE": NVIDIA, "1002": AMD, "ffff": "", " ": ""} {
			if got := Vendor(id); got != want {
				t.Fatalf("%q read as %q", id, got)
			}
		}
	})
}
