package update

import "testing"

func TestRestartPolicy(t *testing.T) {
	for _, tc := range []struct {
		shown string
		want  bool
	}{
		{"Restart=on-failure\nRestartPreventExitStatus=69", true},
		{"Restart=always\nRestartPreventExitStatus=69 75 SIGTERM", false},
		{"RestartForceExitStatus=75\nRestartPreventExitStatus=75\nRestart=always", false},
		{"Restart=on-failure\nSuccessExitStatus=75", false},
		{"Restart=on-success\nSuccessExitStatus=75", true},
		{"Restart=on-success\nSuccessExitStatus=175", false},
		{"Restart=no\nRestartForceExitStatus=69 75", true},
		{"Restart=on-abnormal", false},
		{"", false},
	} {
		state, got := restartPolicy("ActiveState=active\n" + tc.shown)
		if state != "active" || got != tc.want {
			t.Errorf("%q gave state %q and restart %v, want active and %v", tc.shown, state, got, tc.want)
		}
	}
}
