//go:build linux

package proc

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// Verify SocketOwners identifies a child process holding an established loopback TCP client socket,
// recognizes sockets owned by this process itself as known, and returns known=false for unused ports.
func TestSocketOwnersLinux(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	serverAddr := netip.MustParseAddrPort(ln.Addr().String())

	// Accept one connection from a child bash process using /dev/tcp.
	child := exec.Command(bash, "-c", `exec 3<>/dev/tcp/127.0.0.1/$1; read _`, "bash", strconv.Itoa(int(serverAddr.Port())))
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if child.Process != nil {
			_ = child.Process.Kill()
		}
		_ = child.Wait()
	})

	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	clientAddr := netip.MustParseAddrPort(conn.RemoteAddr().String())
	localAddr := netip.MustParseAddrPort(conn.LocalAddr().String())
	pids, known := SocketOwners(clientAddr, localAddr)
	if !known || !slices.Contains(pids, child.Process.Pid) {
		t.Fatalf("SocketOwners(%s, %s) = (%v, %v), want child pid %d", clientAddr, localAddr, pids, known, child.Process.Pid)
	}

	// A socket dialed by this process itself is known with no other owning PIDs.
	selfConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer selfConn.Close()
	acceptedSelf, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer acceptedSelf.Close()
	selfPids, selfKnown := SocketOwners(netip.MustParseAddrPort(acceptedSelf.RemoteAddr().String()),
		netip.MustParseAddrPort(acceptedSelf.LocalAddr().String()))
	if !selfKnown || slices.Contains(selfPids, os.Getpid()) {
		t.Fatalf("SocketOwners(self) = (%v, %v), want known=true without self PID", selfPids, selfKnown)
	}

	// An unused port pair returns known=false.
	if _, ok := SocketOwners(netip.MustParseAddrPort("127.0.0.1:1"), netip.MustParseAddrPort("127.0.0.1:2")); ok {
		t.Fatal("SocketOwners(unused ports) returned known=true, want false")
	}
}

// Verify socketInode requires TCP_ESTABLISHED (state 01) and matches exact IP+port rather than port suffix alone.
func TestSocketInodeMatchesStateAndEndpoint(t *testing.T) {
	c1 := formatProcAddr4(netip.MustParseAddr("127.0.0.1"), 0x1234)
	c2 := formatProcAddr4(netip.MustParseAddr("127.0.0.2"), 0x1234)
	srv := formatProcAddr4(netip.MustParseAddr("127.0.0.1"), 0x5678)

	table := filepath.Join(t.TempDir(), "tcp")
	content := fmt.Sprintf("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n"+
		"   0: %s %s 06 00000000:00000000 00:00000000 00000000 1000 0 11111\n"+
		"   1: %s %s 01 00000000:00000000 00:00000000 00000000 1000 0 22222\n"+
		"   2: %s %s 0A 00000000:00000000 00:00000000 00000000 1000 0 33333\n"+
		"   3: %s %s 01 00000000:00000000 00:00000000 00000000 1000 0 44444\n",
		c1, srv,
		c2, srv,
		c1, srv,
		c1, srv,
	)
	if err := os.WriteFile(table, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := socketInode(table, c1, srv); got != "44444" {
		t.Fatalf("socketInode = %q, want 44444", got)
	}
}
