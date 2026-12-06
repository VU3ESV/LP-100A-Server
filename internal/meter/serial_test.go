package meter

import (
	"testing"
	"time"
)

func TestStoreFrameKeepsResponseVerbatim(t *testing.T) {
	var o Owner
	if raw, _ := o.LastFrame(); raw != nil {
		t.Fatalf("LastFrame before any frame = %q, want nil", raw)
	}

	// A stray echo before the ';' is dropped; the terminator is kept.
	line := []byte("P;1457.00,49.3,005.0,2,N8LP  ,0,2,61.6,1.02\r\n")
	o.storeFrame(line)
	line[1] = 'X' // the stored frame must not alias the serial read buffer

	raw, at := o.LastFrame()
	if want := ";1457.00,49.3,005.0,2,N8LP  ,0,2,61.6,1.02\r\n"; string(raw) != want {
		t.Errorf("LastFrame = %q, want %q", raw, want)
	}
	if time.Since(at) > time.Second {
		t.Errorf("LastFrame time %v is not the store time", at)
	}
}
