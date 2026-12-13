// Package audio converts mono signed PCM16 LE between sample rates.
package audio

import (
	"encoding/binary"
	"errors"
)

// StreamingResampler tracks the fractional sample position across chunks.
// The voice downlink uses the telephone low-pass filter. Other rates retain
// the one-sample-delay linear interpolator.
type StreamingResampler struct {
	from, to, phase int
	prev            int
	started         bool
	phone           *phoneFilter
}

func NewStreamingResampler(from, to int) *StreamingResampler {
	r := &StreamingResampler{from: from, to: to}
	if from == 44100 && to == 8000 {
		r.phone = new(phoneFilter)
	}
	return r
}
func (r *StreamingResampler) Resample(in []byte) ([]byte, error) {
	if len(in)%2 != 0 || r.from <= 0 || r.to <= 0 {
		return nil, errors.New("invalid PCM")
	}
	if r.phone != nil {
		return r.phone.process(in), nil
	}
	out := make([]byte, 0, (len(in)/2*r.to/r.from+1)*2)
	for len(in) > 0 {
		cur := int(int16(binary.LittleEndian.Uint16(in)))
		in = in[2:]
		if !r.started {
			r.prev = cur
			r.started = true
		}
		r.phase += r.to
		for r.phase >= r.from {
			r.phase -= r.from
			sample := (cur*(r.to-r.phase) + r.prev*r.phase) / r.to
			out = binary.LittleEndian.AppendUint16(out, uint16(sample))
		}
		r.prev = cur
	}
	return out, nil
}
