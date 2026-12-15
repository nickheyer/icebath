//go:build windows

package proc

import (
	"os/exec"
	"testing"
	"time"
)

// waitGoneWin polls Gone(pid) for up to 2 seconds and reports whether the process exited.
func waitGoneWin(pid int) bool {
	for range 200 {
		if Gone(pid) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return Gone(pid)
}

// waitActiveZero polls tree.Active() until it reports 0 or times out after 2 seconds.
func waitActiveZero(tree *Tree) (uint32, error) {
	var n uint32
	var err error
	for range 200 {
		n, err = tree.Active()
		if err != nil || n == 0 {
			return n, err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return tree.Active()
}

// waitGrandchildren polls tree.Members() until at least one member other than rootPID appears.
func waitGrandchildren(tree *Tree, rootPID int) []int {
	for range 200 {
		members, err := tree.Members()
		if err != nil {
			return nil
		}
		var out []int
		for _, pid := range members {
			if pid > 0 && pid != rootPID {
				out = append(out, pid)
			}
		}
		if len(out) > 0 {
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

// Verify a Windows Job Object tracks a grandchild after its parent exits, kills it on Wait for a
// default Tree, and keeps it alive until Kill for a Lasting Tree.
func TestTreeHoldsAGrandchildWhoseParentExited(t *testing.T) {
	// Default (non-lasting) tree terminates leftover grandchildren when Wait returns.
	cmd := exec.Command("cmd", "/c", `start /b cmd /c "ping -n 300 127.0.0.1 >NUL"`)
	tree := &Tree{}
	if err := tree.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tree.Kill()
		_ = tree.Close()
	})
	if err := tree.Held(); err != nil {
		t.Skipf("job objects unavailable in this environment: %v", err)
	}
	grandchildren := waitGrandchildren(tree, cmd.Process.Pid)
	if len(grandchildren) == 0 {
		t.Fatal("expected at least one grandchild PID in Job Object before Wait()")
	}
	if err := tree.Wait(); err != nil {
		t.Fatalf("Tree.Wait() = %v, want nil", err)
	}
	if active, err := waitActiveZero(tree); err != nil || active != 0 {
		t.Fatalf("Tree.Active() after Wait() = (%d, %v), want (0, nil)", active, err)
	}
	for _, pid := range grandchildren {
		if !waitGoneWin(pid) {
			t.Fatalf("grandchild pid %d survived Tree.Wait()", pid)
		}
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("Tree.Close() = %v, want nil", err)
	}

	// Lasting tree keeps grandchildren running after Wait and ends them on Kill.
	cmd2 := exec.Command("cmd", "/c", `start /b cmd /c "ping -n 300 127.0.0.1 >NUL"`)
	lasting := &Tree{Lasting: true}
	if err := lasting.Start(cmd2); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = lasting.Kill()
		_ = lasting.Close()
	})
	if len(waitGrandchildren(lasting, cmd2.Process.Pid)) == 0 {
		t.Fatal("expected at least one grandchild PID in lasting Job Object before Wait()")
	}
	if err := lasting.Wait(); err != nil {
		t.Fatalf("lasting Tree.Wait() = %v, want nil", err)
	}
	if active, err := lasting.Active(); err != nil || active == 0 {
		t.Fatalf("lasting Tree.Active() after Wait() = (%d, %v), want (>0, nil)", active, err)
	}
	if err := lasting.Kill(); err != nil {
		t.Fatalf("lasting Tree.Kill() = %v, want nil", err)
	}
	if active, err := waitActiveZero(lasting); err != nil || active != 0 {
		t.Fatalf("lasting Tree.Active() after Kill() = (%d, %v), want (0, nil)", active, err)
	}
	if err := lasting.Close(); err != nil {
		t.Fatalf("lasting Tree.Close() = %v, want nil", err)
	}
}

// Verify Last(false) and Last(true) update Job Object kill-on-close limits and flip Tree.Lasting.
func TestLastSwitchesKillOnClose(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "ping -n 300 127.0.0.1 >NUL")
	tree := &Tree{Lasting: true}
	if err := tree.Start(cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tree.Kill()
		_ = tree.Wait()
		_ = tree.Close()
	})
	if err := tree.Held(); err != nil {
		t.Skipf("job objects unavailable in this environment: %v", err)
	}
	if err := tree.Last(false); err != nil {
		t.Fatalf("Last(false) = %v, want nil", err)
	}
	if tree.Lasting {
		t.Fatal("Tree.Lasting = true after Last(false)")
	}
	if err := tree.Last(true); err != nil {
		t.Fatalf("Last(true) = %v, want nil", err)
	}
	if !tree.Lasting {
		t.Fatal("Tree.Lasting = false after Last(true)")
	}
}
