package audio

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func tone44100(hz, amplitude float64, samples int) []byte {
	pcm := make([]byte, 2*samples)
	for i := range samples {
		x := math.Sin(2*math.Pi*hz*float64(i)/44100 + 0.7)
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(math.Round(amplitude*x))))
	}
	return pcm
}

func downsample(t *testing.T, pcm []byte) []byte {
	t.Helper()
	out, err := NewStreamingResampler(44100, 8000).Resample(pcm)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTelephoneBand(t *testing.T) {
	const amplitude = 26000
	for _, hz := range []float64{100, 300, 800, 1000, 2000, 3000, 3300, 3400, 4000, 4010, 4050, 4100, 4200, 5000, 6900, 8000, 12800, 16000, 20000, 22000} {
		// Measure the last 100 ms (an integral number of periods), after startup.
		pcm := downsample(t, tone44100(hz, amplitude, 8820))[1600:]
		var sum float64
		for i := 0; i < len(pcm); i += 2 {
			x := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))
			sum += x * x
		}
		gain := 10 * math.Log10((sum/800)/(amplitude*amplitude/2))
		t.Logf("%.0f Hz: %.3f dB", hz, gain)
		if hz <= 3400 && math.Abs(gain+1.5) > 0.08 {
			t.Errorf("passband error at %.0f Hz", hz)
		}
		if hz >= 4000 && gain > -45 {
			t.Errorf("alias at %.0f Hz: %.2f dB", hz, gain)
		}
	}
}

func TestTelephoneFractionalDelay(t *testing.T) {
	const hz = 997
	pcm := downsample(t, tone44100(hz, 24000, 44100))
	// Compare against a sine evaluated at the exact fractional input time.
	// This catches reversed phase tables even when the average level is right.
	var worst float64
	for i := 80; i < 8000; i++ {
		instant := float64(i+1)/8000 - 161.0/44100
		want := 24000 * math.Pow(10, -1.5/20) * math.Sin(2*math.Pi*hz*instant+0.7)
		got := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
		worst = math.Max(worst, math.Abs(got-want))
	}
	if worst > 2 {
		t.Fatalf("maximum phase/amplitude error %.3f PCM units", worst)
	}
}

func TestTelephoneChunkBoundaries(t *testing.T) {
	input := tone44100(3377, 32000, 44100+319)
	want := downsample(t, input)
	r := NewStreamingResampler(44100, 8000)
	var got []byte
	for i, offset := 0, 0; offset < len(input); i++ {
		n := []int{1, 2, 7, 441, 19, 1000, 3, 1501, 80, 5}[i%10]
		end := min(len(input), offset+2*n)
		if i%7 == 0 {
			if b, e := r.Resample(nil); e != nil || len(b) != 0 {
				t.Fatal("empty chunk advanced phase")
			}
			if _, e := r.Resample([]byte{1}); e == nil {
				t.Fatal("accepted partial sample")
			}
		}
		chunk, err := r.Resample(input[offset:end])
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, chunk...)
		if len(got)/2 != (end/2)*8000/44100 {
			t.Fatalf("duration drift after %d samples", end/2)
		}
		offset = end
	}
	if !bytes.Equal(got, want) {
		t.Fatal("chunking changed output samples")
	}
}

func TestTelephonePeakHeadroom(t *testing.T) {
	// Full-scale reversals exercise ringing on sharp transitions.
	in := make([]byte, 2*44100)
	for i := range 44100 {
		x := int16(32767)
		if (i/1321)%2 != 0 {
			x = -32768
		}
		binary.LittleEndian.PutUint16(in[i*2:], uint16(x))
	}
	pcm := downsample(t, in)
	peak := 0
	for i := 0; i < len(pcm); i += 2 {
		x := int(int16(binary.LittleEndian.Uint16(pcm[i:])))
		peak = max(peak, x, -x)
	}
	t.Logf("peak on full-scale reversals: %d", peak)
	if peak >= 32767 || peak < 27500 {
		t.Fatal("unexpected headroom", peak)
	}
}

func TestTelephoneOverloadDoesNotWrap(t *testing.T) {
	// A deliberately adversarial waveform can exceed full scale even with
	// headroom. Form it at the last output instant (phase zero).
	for _, positive := range []bool{false, true} {
		pcm := make([]byte, 441*2)
		for i, h := range &phoneBank[0] {
			x := int16(-32768)
			if (h > 0) == positive {
				x = 32767
			}
			binary.LittleEndian.PutUint16(pcm[2*(441-phoneTaps+i):], uint16(x))
		}
		out := downsample(t, pcm)
		last := int16(binary.LittleEndian.Uint16(out[len(out)-2:]))
		if (positive && last != 32767) || (!positive && last != -32768) {
			t.Fatal("overload wrapped", last)
		}
	}
}

func BenchmarkTelephone(b *testing.B) {
	for _, c := range []struct {
		name string
		size int
	}{{"20ms", 882}, {"1s", 44100}} {
		b.Run(c.name, func(b *testing.B) {
			r := NewStreamingResampler(44100, 8000)
			in := tone44100(997, 28000, c.size)
			b.ReportAllocs()
			b.SetBytes(int64(len(in)))
			for b.Loop() {
				out, err := r.Resample(in)
				if err != nil || len(out) != 2*c.size*8000/44100 {
					b.Fatal("bad frame")
				}
			}
			b.ReportMetric(b.Elapsed().Seconds()*1e6*44100/(float64(b.N)*float64(c.size)), "µs/audio_s")
		})
	}
}
