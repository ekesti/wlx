//go:build linux

package wire

import (
	"encoding/binary"
	"os"
	"testing"

	"ekesti.dev/wlx"
	"golang.org/x/sys/unix"
)

// TestWireServerZombieBoundedCap verifies finding #39's server-ID zombie bound:
// destroying many server-created objects keeps len(serverObjs) bounded to
// maxServerZombies while never evicting live server objects.
func TestWireServerZombieBoundedCap(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])

	conn, err := ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	offerIface := &wlx.InterfaceDesc{
		Name:    "wl_data_offer",
		Version: 3,
		Requests: []wlx.MsgDesc{
			{Name: "accept", Signature: "u?s"},
			{Name: "receive", Signature: "sh"},
			{Name: "destroy", Signature: "", IsDestructor: true},
		},
	}

	// Install one long-lived server object that MUST NOT be evicted.
	conn.mu.Lock()
	liveGen, err := conn.installServerObjLocked(minServerID, offerIface, 3, false)
	if err != nil {
		conn.mu.Unlock()
		t.Fatalf("install live server obj: %v", err)
	}

	// Create and destroy 600 (> 2*maxServerZombies) transient server objects.
	for i := uint32(1); i <= 600; i++ {
		id := minServerID + i
		if _, err := conn.installServerObjLocked(id, offerIface, 3, false); err != nil {
			conn.mu.Unlock()
			t.Fatalf("install server obj %#x: %v", id, err)
		}
		conn.markZombieLocked(id)
	}

	totalEntries := len(conn.serverObjs)
	zombieCount := conn.serverZombieCount
	liveEntry := conn.serverObjs[minServerID]
	conn.mu.Unlock()

	if liveEntry == nil || !liveEntry.alive || liveEntry.gen != liveGen {
		t.Fatalf("long-lived server object was evicted or corrupted: %+v", liveEntry)
	}
	if zombieCount > maxServerZombies {
		t.Fatalf("serverZombieCount = %d, exceeds maxServerZombies (%d)", zombieCount, maxServerZombies)
	}
	if totalEntries > maxServerZombies+1 {
		t.Fatalf("len(serverObjs) = %d, exceeds maxServerZombies+1 (%d)", totalEntries, maxServerZombies+1)
	}
}

// TestWireInboundQueueLimitClosesFDs verifies finding #42:
// exceeding maxInBytes or maxInFDs triggers a fatal error and closes all
// queued FDs immediately without leaking until Close.
func TestWireInboundQueueLimitClosesFDs(t *testing.T) {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("cannot read /proc/self/fd: %v", err)
	}
	beforeFDs := len(entries)

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	conn, err := ConnectFD(fds[0])
	if err != nil {
		_ = unix.Close(fds[1])
		t.Fatalf("ConnectFD: %v", err)
	}

	// Pre-fill inbound buffer just below maxInBytes and queue 2 real memfds,
	// then send enough bytes to push past maxInBytes.
	m1, err := unix.MemfdCreate("limit-test-1", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("MemfdCreate: %v", err)
	}
	m2, err := unix.MemfdCreate("limit-test-2", unix.MFD_CLOEXEC)
	if err != nil {
		_ = unix.Close(m1)
		t.Fatalf("MemfdCreate: %v", err)
	}
	conn.mu.Lock()
	conn.inBytes = make([]byte, maxInBytes-4)
	conn.inFDs = append(conn.inFDs, m1, m2)
	conn.mu.Unlock()

	// Send 16 bytes + another memfd across the socket to cross maxInBytes.
	m3, err := unix.MemfdCreate("limit-test-3", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatalf("MemfdCreate: %v", err)
	}
	var payload [16]byte
	binary.LittleEndian.PutUint32(payload[0:4], 1)
	oob := unix.UnixRights(m3)
	if _, err := unix.SendmsgN(fds[1], payload[:], oob, nil, unix.MSG_NOSIGNAL); err != nil {
		_ = unix.Close(m3)
		t.Fatalf("SendmsgN: %v", err)
	}
	_ = unix.Close(m3)

	if err := conn.ReadEvents(); err == nil {
		t.Fatalf("expected inbound queue limit error, got nil")
	}
	// All queued inbound FDs must already be closed BEFORE conn.Close().
	if _, ferr := unix.FcntlInt(uintptr(m1), unix.F_GETFD, 0); !errorsIsEBADF(ferr) {
		t.Fatalf("m1 (%d) still open after fatal queue-limit error: %v", m1, ferr)
	}
	if _, ferr := unix.FcntlInt(uintptr(m2), unix.F_GETFD, 0); !errorsIsEBADF(ferr) {
		t.Fatalf("m2 (%d) still open after fatal queue-limit error: %v", m2, ferr)
	}

	_ = conn.Close()
	_ = unix.Close(fds[1])

	afterEntries, err := os.ReadDir("/proc/self/fd")
	if err == nil && len(afterEntries) != beforeFDs {
		t.Fatalf("FD leak after inbound queue limit error: before=%d after=%d", beforeFDs, len(afterEntries))
	}
}

func errorsIsEBADF(err error) bool {
	return err == unix.EBADF
}

// TestWireCountMsgFDsRespectsSinceVersion verifies finding #38's since-version
// FD counting: a "2h" event only requires an FD when bound at version >= 2.
func TestWireCountMsgFDsRespectsSinceVersion(t *testing.T) {
	msg := &wlx.MsgDesc{Name: "fd_v2", Signature: "2h"}
	if got := countMsgFDs(1, msg); got != 0 {
		t.Fatalf("countMsgFDs(v1, \"2h\") = %d, want 0", got)
	}
	if got := countMsgFDs(2, msg); got != 1 {
		t.Fatalf("countMsgFDs(v2, \"2h\") = %d, want 1", got)
	}
	if got := countMsgFDs(3, &wlx.MsgDesc{Name: "two_fds", Signature: "2uh?sh"}); got != 2 {
		t.Fatalf("countMsgFDs(v3, \"2uh?sh\") = %d, want 2", got)
	}
}
