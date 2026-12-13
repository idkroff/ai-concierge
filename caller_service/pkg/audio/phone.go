package audio

import (
	"encoding/binary"
	"math"
)

// 44100 -> 8000 is exactly 80/441. A 321-tap Blackman-windowed sinc
// centered at 3.7 kHz leaves the telephone band below 3.4 kHz intact.
// Its fixed delay is 160 input samples (3.63 ms), not one delay per chunk.
const (
	phonePhases = 80
	phoneStep   = 441
	phoneTaps   = 321
	phoneCenter = phoneTaps / 2
	phoneCutoff = 3700.0 / 44100
	phoneGain   = 0.8413951416451951 // -1.5 dB of headroom for reconstruction peaks
	phoneQ      = 28
)

// The 100 KiB coefficient bank is read-only and shared by every call.
var phoneBank = func() *[phonePhases][phoneTaps]int32 {
	bank := new([phonePhases][phoneTaps]int32)
	for p := range bank {
		var kernel [phoneTaps]float64
		var total float64
		for i := range kernel {
			// Samples are ordered oldest first. The desired output instant is
			// p/80 of a sample before the center of the latest input window.
			x := float64(i-phoneCenter) + float64(p)/phonePhases
			if math.Abs(x) >= phoneCenter {
				continue
			}
			w := math.Pi * x / phoneCenter
			window := 0.42 + 0.5*math.Cos(w) + 0.08*math.Cos(2*w)
			sinc := 2 * phoneCutoff
			if x != 0 {
				sinc = math.Sin(2*math.Pi*phoneCutoff*x) / (math.Pi * x)
			}
			kernel[i] = window * sinc
			total += kernel[i]
		}
		for i, h := range kernel {
			bank[p][i] = int32(math.Round(h * phoneGain * (1 << phoneQ) / total))
		}
	}
	return bank
}()

type phoneFilter struct {
	// Mirrored circular history keeps the convolution contiguous, including
	// when the write cursor wraps. No chunk-sized scratch buffers are needed.
	samples     [2 * phoneTaps]int16
	next, phase int
}

func (f *phoneFilter) process(in []byte) []byte {
	n := (len(in)/2*phonePhases + f.phase) / phoneStep
	out := make([]byte, 2*n)
	at := 0
	for len(in) > 0 {
		x := int16(binary.LittleEndian.Uint16(in))
		in = in[2:]
		f.samples[f.next], f.samples[f.next+phoneTaps] = x, x
		f.next++
		if f.next == phoneTaps {
			f.next = 0
		}
		f.phase += phonePhases
		if f.phase < phoneStep {
			continue
		}
		f.phase -= phoneStep
		samples := f.samples[f.next : f.next+phoneTaps]
		var sum int64
		for i, h := range &phoneBank[f.phase] {
			sum += int64(samples[i]) * int64(h)
		}
		// Saturate on pathological input instead of wrapping to the other rail.
		y := (sum + (1 << (phoneQ - 1))) >> phoneQ
		binary.LittleEndian.PutUint16(out[at:], uint16(max(-32768, min(32767, y))))
		at += 2
	}
	return out
}
