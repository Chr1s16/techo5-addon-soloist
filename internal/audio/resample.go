package audio

import (
	"encoding/binary"
	"math"
)

const TargetRate = 48000

// Resampler converts S16_LE PCM (mono or stereo) from any input rate to 48000 Hz stereo S16_LE
// using Catmull-Rom cubic interpolation. When the input is already 48000 Hz stereo, Process is a
// zero-allocation pass-through.
type Resampler struct {
	inRate   int
	channels int
	ratio    float64 // inRate / TargetRate
	pos      float64
	hist     [4][2]float64 // last 4 stereo frames for continuity across chunks
	histLen  int
	inBuf    [][2]float64
}

func NewResampler(inRate, channels int) *Resampler {
	if inRate <= 0 {
		inRate = 44100
	}
	if channels < 1 {
		channels = 2
	}
	return &Resampler{
		inRate:   inRate,
		channels: channels,
		ratio:    float64(inRate) / float64(TargetRate),
	}
}

func (r *Resampler) Reset() {
	r.pos = 0
	r.histLen = 0
}

func catmullRom(y0, y1, y2, y3, t float64) float64 {
	t2 := t * t
	t3 := t2 * t
	return 0.5 * ((2 * y1) +
		(-y0+y2)*t +
		(2*y0-5*y1+4*y2-y3)*t2 +
		(-y0+3*y1-3*y2+y3)*t3)
}

func clamp16(v float64) int16 {
	if v > 32767.0 {
		return 32767
	}
	if v < -32768.0 {
		return -32768
	}
	return int16(math.Round(v))
}

// Process converts raw S16_LE input bytes into 48000 Hz stereo S16_LE bytes.
func (r *Resampler) Process(in []byte, out []byte) []byte {
	if len(in) == 0 {
		return out[:0]
	}
	if r.inRate == TargetRate && r.channels == 2 {
		n := len(in) &^ 3
		out = append(out[:0], in[:n]...)
		return out
	}

	frameBytes := r.channels * 2
	nFrames := len(in) / frameBytes
	if nFrames == 0 {
		return out[:0]
	}

	total := r.histLen + nFrames
	if cap(r.inBuf) < total {
		r.inBuf = make([][2]float64, total)
	} else {
		r.inBuf = r.inBuf[:total]
	}
	for i := 0; i < r.histLen; i++ {
		r.inBuf[i] = r.hist[i]
	}
	for i := 0; i < nFrames; i++ {
		off := i * frameBytes
		l := float64(int16(binary.LittleEndian.Uint16(in[off : off+2])))
		var rv float64
		if r.channels >= 2 {
			rv = float64(int16(binary.LittleEndian.Uint16(in[off+2 : off+4])))
		} else {
			rv = l
		}
		r.inBuf[r.histLen+i] = [2]float64{l, rv}
	}

	out = out[:0]
	if total < 4 {
		for i := 0; i < total; i++ {
			r.hist[i] = r.inBuf[i]
		}
		r.histLen = total
		return out
	}

	// Start interpolating once we have at least 1 frame of history before pos.
	if r.pos < 1.0 && r.histLen == 0 {
		r.pos = 1.0
	}

	limit := float64(total - 2)
	var sample [4]byte
	for r.pos < limit {
		idx := int(r.pos)
		t := r.pos - float64(idx)
		p0, p1, p2, p3 := r.inBuf[idx-1], r.inBuf[idx], r.inBuf[idx+1], r.inBuf[idx+2]
		ls := clamp16(catmullRom(p0[0], p1[0], p2[0], p3[0], t))
		rs := clamp16(catmullRom(p0[1], p1[1], p2[1], p3[1], t))
		binary.LittleEndian.PutUint16(sample[0:2], uint16(ls))
		binary.LittleEndian.PutUint16(sample[2:4], uint16(rs))
		out = append(out, sample[:]...)
		r.pos += r.ratio
	}

	// Keep the last 3 frames as history for the next chunk.
	keep := 3
	if total < keep {
		keep = total
	}
	shift := total - keep
	for i := 0; i < keep; i++ {
		r.hist[i] = r.inBuf[shift+i]
	}
	r.histLen = keep
	r.pos -= float64(shift)
	if r.pos < 1.0 {
		r.pos = 1.0
	}
	return out
}
