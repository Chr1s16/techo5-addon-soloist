package audio

import (
	"encoding/binary"
	"math"
	"testing"
)

func tone(frames int, amp int16) []byte {
	b := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		v := amp
		if i%2 == 1 {
			v = -amp
		}
		binary.LittleEndian.PutUint16(b[i*4:], uint16(v))
		binary.LittleEndian.PutUint16(b[i*4+2:], uint16(v))
	}
	return b
}

func sample(b []byte, frame int) int {
	return int(int16(binary.LittleEndian.Uint16(b[frame*4:])))
}

func TestSoftGainCurve(t *testing.T) {
	if SoftGain(0) != 0 || SoftGain(-5) != 0 {
		t.Fatal("0% must be silent")
	}
	if SoftGain(100) != 1 || SoftGain(150) != 1 {
		t.Fatal("100% must be unity")
	}
	if g := SoftGain(50); math.Abs(g-0.125) > 1e-9 {
		t.Fatalf("50%%: got %v, want 0.125 (cubic)", g)
	}
	prev := 0.0
	for p := 1; p <= 100; p++ {
		g := SoftGain(p)
		if g <= prev {
			t.Fatalf("gain not increasing at %d%%", p)
		}
		prev = g
	}
}

func TestSoftVolumeScalesAndRamps(t *testing.T) {
	b := NewBridge("", "", nil)
	b.SetSoftVolume(true, 100)
	pcm := tone(4800, 10000) // 100 ms
	b.applyGain(pcm)
	if sample(pcm, 4000) != 10000 {
		t.Fatalf("unity gain changed sample: %d", sample(pcm, 4000))
	}

	b.SetSoftVolumePct(50) // target 0.125
	pcm = tone(4800, 10000)
	b.applyGain(pcm)
	first := sample(pcm, 0)
	if first > 10000 || first < 9000 {
		t.Fatalf("ramp should start near the old gain, got %d", first)
	}
	// 40 ms ramp = 1920 frames; after that the level is steady at 0.125.
	end := sample(pcm, 3000)
	if math.Abs(float64(end)-1250) > 3 {
		t.Fatalf("after ramp got %d, want about 1250", end)
	}
	prev := first
	for i := 1; i < 1900; i++ {
		s := sample(pcm, i)
		mag, pm := s, prev
		if mag < 0 {
			mag = -mag
		}
		if pm < 0 {
			pm = -pm
		}
		if mag > pm+1 {
			t.Fatalf("ramp not monotonic at frame %d: %d after %d", i, s, prev)
		}
		prev = s
	}
}

func TestSoftVolumeOffPassesUnchanged(t *testing.T) {
	b := NewBridge("", "", nil)
	b.SetSoftVolume(true, 20)
	pcm := tone(9600, 8000)
	b.applyGain(pcm)
	b.SetSoftVolume(false, 20) // sync turned on: back to unity, ramped
	pcm = tone(9600, 8000)
	b.applyGain(pcm)
	if sample(pcm, 9000) != 8000 {
		t.Fatalf("sync on must pass samples unchanged, got %d", sample(pcm, 9000))
	}
	b.SetSoftVolumePct(10) // ignored while off
	pcm = tone(4800, 8000)
	b.applyGain(pcm)
	if sample(pcm, 100) != 8000 {
		t.Fatalf("volume report while sync is on changed the gain: %d", sample(pcm, 100))
	}
}

func TestSoftVolumeStartsAtLevel(t *testing.T) {
	b := NewBridge("", "", nil)
	b.SetSoftVolume(true, 50)
	pcm := tone(480, 10000)
	b.applyGain(pcm)
	if math.Abs(float64(sample(pcm, 0))-1250) > 3 {
		t.Fatalf("first samples should already be at the start volume, got %d", sample(pcm, 0))
	}
}
