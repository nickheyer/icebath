package gateway

import (
	"strings"
	"testing"
)

// Verify that the notice sent when a session moves into a chat describes each restored protection
// (command approvals, profile approval mode, and writable loop/heartbeat folders) and the reason.
func TestTightenedNoticesNameWhatWasTurnedBackOn(t *testing.T) {
	folders := []string{"/srv/site", "/srv/notes"}
	for _, c := range []struct {
		name string
		put  Tightened
		why  string
		says []string
		not  []string
	}{
		{"asks", Tightened{Asks: true}, loosenShared, []string{"It asks before risky commands again", "shared with everyone in this chat."},
			[]string{"/srv/site"}},
		{"folders", Tightened{Folders: folders}, loosenShared, []string{"/srv/site and /srv/notes", "They ask before editing files there"},
			[]string{"risky commands"}},
		{"both", Tightened{Asks: true, Folders: folders}, loosenAdmin, []string{"ran commands and edited files in /srv/site and " +
			"/srv/notes", "It asks before risky commands again", "only a chat admin can disable that."}, nil},
		{"fewer", Tightened{Fewer: true}, loosenShared, []string{"used a looser approval mode than its profile",
			"It follows its profile's approval mode again", "shared with everyone in this chat."}, []string{"/srv/site", "ran commands"}},
		{"fewer and folders", Tightened{Fewer: true, Folders: folders}, loosenAdmin, []string{"used a looser approval mode than " +
			"its profile", "edited files in /srv/site and /srv/notes", "It follows its profile's approval mode again",
			"its loop and heartbeat ask before editing files there", "only a chat admin can disable that."}, []string{"ran commands"}},
	} {
		said := tightenedNotice(c.put, c.why)
		for _, want := range c.says {
			if !strings.Contains(said, want) {
				t.Errorf("%s: notice %q does not say %q", c.name, said, want)
			}
		}
		for _, unwanted := range c.not {
			if strings.Contains(said, unwanted) {
				t.Errorf("%s: notice %q says %q", c.name, said, unwanted)
			}
		}
	}
}
