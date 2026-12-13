package audio

import (
	"encoding/binary"
	"sync/atomic"
)

// Meter is safe to snapshot while a stream shuts down. No sample is kept.
// "Loud" distinguishes an actual signal from codec noise, not human speech.
type Meter struct {
	frames, samples, nonzero, loud atomic.Uint64
}
type Levels struct {
	Frames  uint64 `json:"frames"`
	Samples uint64 `json:"samples"`
	Nonzero uint64 `json:"nonzero"`
	Loud    uint64 `json:"above_256"`
}

func (m *Meter) Add(pcm []byte) {
	var nonzero, loud uint64
	for i := 0; i+1 < len(pcm); i += 2 {
		sample := int16(binary.LittleEndian.Uint16(pcm[i:]))
		if sample != 0 {
			nonzero++
		}
		if sample > 256 || sample < -256 {
			loud++
		}
	}
	m.frames.Add(1)
	m.samples.Add(uint64(len(pcm) / 2))
	m.nonzero.Add(nonzero)
	m.loud.Add(loud)
}
func (m *Meter) Levels() Levels {
	return Levels{m.frames.Load(), m.samples.Load(), m.nonzero.Load(), m.loud.Load()}
}
