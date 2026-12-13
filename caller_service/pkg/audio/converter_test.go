package audio

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestContinuousPCM(t *testing.T) {
	in := make([]byte, 320)
	for i := 0; i < len(in); i += 2 {
		binary.LittleEndian.PutUint16(in[i:], 1200)
	}
	out, err := NewStreamingResampler(8000, 24000).Resample(in)
	if err != nil || !bytes.Equal(out, bytes.Repeat(in, 3)) {
		t.Fatal("boundary sample corrupted")
	}
	r := NewStreamingResampler(44100, 8000)
	var n int
	for range 441 {
		o, e := r.Resample(make([]byte, 2000))
		if e != nil {
			t.Fatal(e)
		}
		n += len(o)
	}
	if n != 160000 {
		t.Fatalf("duration drift: %d bytes", n)
	}
	if _, e := r.Resample([]byte{1}); e == nil {
		t.Fatal("incomplete sample accepted")
	}
}
