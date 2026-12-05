//go:build linux

package data_test

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/ekesti/wlx/data"
	"golang.org/x/sys/unix"
)

func TestWriteAllFDLargePayload(t *testing.T) {
	for _, nonblock := range []bool{false, true} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if nonblock {
			if err := unix.SetNonblock(int(w.Fd()), true); err != nil {
				_ = r.Close()
				_ = w.Close()
				t.Fatal(err)
			}
		}

		want := bytes.Repeat([]byte("WLX-DATA-PIPE-"), 16000) // ~224KB > 64KB Linux pipe buffer
		go func() {
			data.WriteAllFD(int(w.Fd()), want)
			_ = w.Close()
		}()
		got, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatalf("nonblock=%v ReadAll: %v", nonblock, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("nonblock=%v read len=%d, want %d", nonblock, len(got), len(want))
		}
	}
}
