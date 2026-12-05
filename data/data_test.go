//go:build linux

package data_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/ekesti/wlx/data"
	"github.com/ekesti/wlx/proto/core"
	"github.com/ekesti/wlx/proto/wlr"
	"github.com/ekesti/wlx/proto/wp"
	"github.com/ekesti/wlx/wire"
	"golang.org/x/sys/unix"
)

func TestSetSelectionLargePayloadInvalidMIMEAndExtPreference(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[1])
	conn, err := wire.ConnectFD(fds[0])
	if err != nil {
		t.Fatalf("ConnectFD: %v", err)
	}
	defer conn.Close()

	dev := data.New(conn, data.Handler{})
	defer dev.Close()

	disp := core.DisplayFromObject(conn.Display())
	reg, _ := disp.GetRegistry()
	seatObj, _ := reg.Bind(1, &core.SeatInterface, 1)

	// Advertise zwlr_data_control_manager_v1 BEFORE ext_data_control_manager_v1:
	// ext must still win once seat is bound.
	if !dev.HandleGlobal(reg, 2, wlr.DataControlManagerV1Interface.Name, 2) {
		t.Fatal("wlr global not claimed")
	}
	if !dev.HandleGlobal(reg, 3, wp.DataControlManagerV1Interface.Name, 1) {
		t.Fatal("ext global not claimed")
	}
	dev.BindSeat(core.SeatFromObject(seatObj))
	if !dev.HasDataControl() {
		t.Fatal("HasDataControl() = false")
	}

	// Publish valid >64KB payload.
	want := bytes.Repeat([]byte("WLX-DATA-LARGE-PAYLOAD-"), 12000)
	if err := dev.SetSelection(map[string][]byte{"text/plain": want}, 0, nil); err != nil {
		t.Fatalf("SetSelection valid: %v", err)
	}
	if !dev.OwnsSelection() {
		t.Fatal("OwnsSelection = false after valid SetSelection")
	}

	// Invalid MIME containing NUL must fail and preserve existing selection ownership.
	if err := dev.SetSelection(map[string][]byte{"bad\x00mime": []byte("x")}, 0, nil); err == nil {
		t.Fatal("SetSelection with embedded NUL MIME unexpectedly succeeded")
	}
	if !dev.OwnsSelection() {
		t.Fatal("failed SetSelection clobbered previous ownership")
	}

	// Simulate compositor sending ext_data_control_source_v1.send("text/plain", pipeWriteFD)
	// over a blocking pipe to verify large (>64KB) transfer completes cleanly.
	// IDs: display=1, reg=2, seat=3, wlrMgr=4, extMgr=5, extDev=6, src=7.
	const srcID = 7
	var pipeFDs [2]int
	if err := unix.Pipe2(pipeFDs[:], unix.O_CLOEXEC); err != nil {
		t.Fatalf("Pipe2: %v", err)
	}
	defer unix.Close(pipeFDs[0])

	mime := "text/plain\x00"
	padded := (len(mime) + 3) &^ 3
	var msg []byte
	msg = binary.LittleEndian.AppendUint32(msg, srcID)
	msg = binary.LittleEndian.AppendUint32(msg, uint32((12+padded)<<16)) // send opcode 0
	msg = binary.LittleEndian.AppendUint32(msg, uint32(len(mime)))
	msg = append(msg, mime...)
	for len(msg)%4 != 0 {
		msg = append(msg, 0)
	}
	if _, err := unix.SendmsgN(fds[1], msg, unix.UnixRights(pipeFDs[1]), nil, unix.MSG_NOSIGNAL); err != nil {
		_ = unix.Close(pipeFDs[1])
		t.Fatalf("sendmsg: %v", err)
	}
	_ = unix.Close(pipeFDs[1])

	if err := conn.ReadEvents(); err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if err := conn.DispatchPending(); err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}

	rFile := &fdReader{fd: pipeFDs[0]}
	got, err := io.ReadAll(rFile)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("large clipboard transfer len=%d, want %d", len(got), len(want))
	}
}

type fdReader struct{ fd int }

func (r *fdReader) Read(p []byte) (int, error) {
	n, err := unix.Read(r.fd, p)
	if n == 0 && err == nil {
		return 0, io.EOF
	}
	return n, err
}
