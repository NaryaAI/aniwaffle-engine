package main

import (
	"encoding/binary"
	"math"
)

type wave struct {
	rate, channels int
	samples        []int16
}

func pcmSamples(b []byte) []int16 {
	s := make([]int16, len(b)/2)
	for i := range s {
		s[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
	}
	return s
}

func (w wave) encode() []byte {
	size := len(w.samples) * 2
	b := make([]byte, 0, 44+size)
	le := binary.LittleEndian
	b = append(b, "RIFF"...)
	b = le.AppendUint32(b, uint32(36+size))
	b = append(b, "WAVEfmt "...)
	b = le.AppendUint32(b, 16)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint16(b, uint16(w.channels))
	b = le.AppendUint32(b, uint32(w.rate))
	b = le.AppendUint32(b, uint32(w.rate*w.channels*2))
	b = le.AppendUint16(b, uint16(w.channels*2))
	b = le.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = le.AppendUint32(b, uint32(size))
	for _, s := range w.samples {
		b = le.AppendUint16(b, uint16(s))
	}
	return b
}

// convert changes the rate and channel count. Going down, it averages the samples it merges.
func (w wave) convert(rate, channels int) wave {
	in := len(w.samples) / w.channels
	at := func(i, c int) float64 {
		i = min(i, in-1)
		if channels == 1 && w.channels == 2 {
			return (float64(w.samples[i*2]) + float64(w.samples[i*2+1])) / 2
		}
		return float64(w.samples[i*w.channels+c%w.channels])
	}
	if in == 0 || (rate == w.rate && channels == w.channels) {
		w.rate, w.channels = rate, channels
		return w
	}
	step := float64(w.rate) / float64(rate)
	frames := in * rate / w.rate
	out := make([]int16, 0, frames*channels)
	for n := range frames {
		pos := float64(n) * step
		i, f := int(pos), pos-math.Floor(pos)
		for c := range channels {
			v := at(i, c)*(1-f) + at(i+1, c)*f
			if step > 1 {
				v = 0
				for k := range int(step + 0.5) {
					v += at(i+k, c)
				}
				v /= math.Floor(step + 0.5)
			}
			out = append(out, int16(v))
		}
	}
	return wave{rate, channels, out}
}

// finish applies the settings that do carry over: volume and the silence before and after.
func (w wave) finish(volume, before, after float64) wave {
	silence := func(seconds float64) []int16 {
		return make([]int16, int(min(max(seconds, 0), 60)*float64(w.rate))*w.channels)
	}
	out := silence(before)
	for _, s := range w.samples {
		out = append(out, int16(min(max(float64(s)*volume, -32768), 32767)))
	}
	w.samples = append(out, silence(after)...)
	return w
}
