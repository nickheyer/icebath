package signins

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
)

// TestListenOpensTheFlowsOwnLoopbackListener verifies that the listener an extension asks for is opened through the flow's prompter,
// which is told of it so that a pasted address reaches it, and that an address on any port that does not name this computer is
// refused, as one on a set port is, rather than listened at for every computer on the network.
func TestListenOpensTheFlowsOwnLoopbackListener(t *testing.T) {
	var told []*credentials.Callback
	p := &credentials.Prompter{Opened: func(back *credentials.Callback) { told = append(told, back) }}
	for _, address := range []string{"http://0.0.0.0:0/callback", "http://0.0.0.0/callback", "http://[::]:0/callback",
		"http://192.0.2.1:0/callback"} {
		if back, err := listen(p, address, "Demo", t.TempDir()); err == nil {
			back.Close()
			t.Fatalf("listen(%q) opened a listener that does not name this computer", address)
		}
	}
	if len(told) != 0 {
		t.Fatalf("refused addresses were told of as listeners: %v", told)
	}
	for _, address := range []string{"http://127.0.0.1:0/callback", "http:///callback", "http://localhost/callback"} {
		back, err := listen(p, address, "Demo", t.TempDir())
		if err != nil {
			t.Fatalf("listen(%q) = %v", address, err)
		}
		back.Close()
		if len(told) == 0 || told[len(told)-1] != back {
			t.Fatalf("listen(%q) opened %p without telling the flow of it (told %v)", address, back, told)
		}
	}
}
