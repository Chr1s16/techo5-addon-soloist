package audio

import (
	"encoding/binary"
	"math"
)

// Soft volume, as librespot's cubic curve: a slider position p (0..1) maps to an
// amplitude of p^3, which follows perceived loudness better than a straight line.
// Gain changes are ramped over rampMillis so a slider move does not click.

const rampMillis = 40

// SoftGain returns the amplitude for a volume percentage (0..100).
func SoftGain(pct int) float64 {
	if pct <= 0 {
		return 0
	}
	if pct >= 100 {
		return 1
	}
	p := float64(pct) / 100
	return p * p * p
}

// SetSoftVolume turns software volume on or off. When it is off (volume sync with
// the device is on) the samples pass unchanged. pct is the slider position to use.
func (b *Bridge) SetSoftVolume(on bool, pct int) {
	b.gainMu.Lock()
	b.softOn = on
	b.targetGain = SoftGain(pct)
	if !on {
		b.targetGain = 1
	}
	b.gainMu.Unlock()
}

// SetSoftVolumePct sets the slider position used while software volume is on.
func (b *Bridge) SetSoftVolumePct(pct int) {
	b.gainMu.Lock()
	if b.softOn {
		b.targetGain = SoftGain(pct)
	}
	b.gainMu.Unlock()
}

// applyGain scales 48 kHz stereo S16_LE samples in place, ramping toward the target.
func (b *Bridge) applyGain(pcm []byte) {
	b.gainMu.Lock()
	defer b.gainMu.Unlock()
	target := 1.0
	if b.softOn {
		target = b.targetGain
	}
	if !b.gainInit {
		b.curGain = target
		b.gainInit = true
	}
	if b.curGain == target && target == 1 {
		return
	}
	frames := len(pcm) / 4
	if frames == 0 {
		return
	}
	step := 1.0 / float64(48000*rampMillis/1000)
	for i := 0; i < frames; i++ {
		if b.curGain < target {
			b.curGain = math.Min(target, b.curGain+step)
		} else if b.curGain > target {
			b.curGain = math.Max(target, b.curGain-step)
		}
		g := b.curGain
		if g == 1 {
			continue
		}
		for c := 0; c < 2; c++ {
			o := i*4 + c*2
			s := int16(binary.LittleEndian.Uint16(pcm[o : o+2]))
			v := math.Round(float64(s) * g)
			if v > 32767 {
				v = 32767
			} else if v < -32768 {
				v = -32768
			}
			binary.LittleEndian.PutUint16(pcm[o:o+2], uint16(int16(v)))
		}
	}
}
