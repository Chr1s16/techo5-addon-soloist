package audio

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Stats holds live audio bridge health counters exposed to Home Assistant and logs.
type Stats struct {
	Rate      int
	Underruns uint64
	Waits     uint64
	Drops     uint64
	BytesOut  uint64
	Playing   bool
}

func (s Stats) Summary() string {
	r := s.Rate
	if r == 0 {
		r = 44100
	}
	return fmt.Sprintf("%dHz->48kHz | underruns: %d, waits: %d, drops: %d",
		r, s.Underruns, s.Waits, s.Drops)
}

// Bridge accepts framed PCM + control packets from libpulse.so.0 on shimSock, resamples to
// 48000 Hz stereo S16_LE, and streams to TECHO5's audio.sock with natural backpressure.
type Bridge struct {
	shimSock  string
	audioSock string
	onVolume  func(pct int)

	mu        sync.Mutex
	audioConn net.Conn
	held      bool
	corked    bool
	rate      int
	channels  int

	gainMu     sync.Mutex
	softOn     bool
	targetGain float64
	curGain    float64
	gainInit   bool

	underruns atomic.Uint64
	waits     atomic.Uint64
	drops     atomic.Uint64
	bytesOut  atomic.Uint64
	playing   atomic.Bool
}

func NewBridge(shimSock, audioSock string, onVolume func(pct int)) *Bridge {
	return &Bridge{
		shimSock:  shimSock,
		audioSock: audioSock,
		onVolume:  onVolume,
		rate:      44100,
		channels:  2,
		corked:    true,
	}
}

// SetVolumeHandler sets the callback for volume reports from the shim.
func (b *Bridge) SetVolumeHandler(fn func(pct int)) {
	b.onVolume = fn
}

func (b *Bridge) SetHeld(held bool) {
	b.mu.Lock()
	prev := b.held
	b.held = held
	b.mu.Unlock()
	if prev != held {
		log.Printf("audio: device hold -> %v", held)
	}
}

func (b *Bridge) Stats() Stats {
	b.mu.Lock()
	r := b.rate
	b.mu.Unlock()
	return Stats{
		Rate:      r,
		Underruns: b.underruns.Load(),
		Waits:     b.waits.Load(),
		Drops:     b.drops.Load(),
		BytesOut:  b.bytesOut.Load(),
		Playing:   b.playing.Load(),
	}
}

func (b *Bridge) Run(ctx context.Context) error {
	_ = os.Remove(b.shimSock)
	ln, err := net.Listen("unix", b.shimSock)
	if err != nil {
		return fmt.Errorf("audio bridge listen %s: %w", b.shimSock, err)
	}
	_ = os.Chmod(b.shimSock, 0o600)
	defer func() {
		ln.Close()
		_ = os.Remove(b.shimSock)
		b.closeAudio()
	}()

	go func() {
		<-ctx.Done()
		ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go b.handleShim(ctx, conn)
	}
}

func (b *Bridge) ensureAudio() (net.Conn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.audioConn != nil {
		return b.audioConn, nil
	}
	if b.audioSock == "" {
		return nil, fmt.Errorf("audio.sock path empty")
	}
	conn, err := net.DialTimeout("unix", b.audioSock, 2*time.Second)
	if err != nil {
		return nil, err
	}
	b.audioConn = conn
	return conn, nil
}

func (b *Bridge) closeAudio() {
	b.mu.Lock()
	c := b.audioConn
	b.audioConn = nil
	b.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	b.playing.Store(false)
}

func (b *Bridge) handleShim(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	resampler := NewResampler(44100, 2)
	var hdr [8]byte
	var payload []byte
	var pcm48 []byte
	var lastChunk time.Time

	for {
		if ctx.Err() != nil {
			return
		}
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			if err != io.EOF && ctx.Err() == nil {
				log.Printf("audio: shim disconnected: %v", err)
			}
			b.closeAudio()
			return
		}
		msgType := hdr[0]
		n := binary.LittleEndian.Uint32(hdr[4:8])
		if n > 256*1024 {
			log.Printf("audio: oversized shim frame %d, closing", n)
			b.closeAudio()
			return
		}
		if cap(payload) < int(n) {
			payload = make([]byte, n)
		} else {
			payload = payload[:n]
		}
		if n > 0 {
			if _, err := io.ReadFull(conn, payload); err != nil {
				b.closeAudio()
				return
			}
		}

		switch msgType {
		case 'F': // format: uint32 rate, uint16 channels, uint16 fmt
			if len(payload) >= 6 {
				rate := int(binary.LittleEndian.Uint32(payload[0:4]))
				ch := int(binary.LittleEndian.Uint16(payload[4:6]))
				b.mu.Lock()
				b.rate = rate
				b.channels = ch
				b.mu.Unlock()
				resampler = NewResampler(rate, ch)
				log.Printf("audio: stream format %d Hz, %d ch", rate, ch)
			}

		case 'C': // cork: 0=play, 1=pause
			if len(payload) >= 1 {
				corked := payload[0] != 0
				b.mu.Lock()
				b.corked = corked
				b.mu.Unlock()
				if corked {
					b.closeAudio()
					lastChunk = time.Time{}
				}
			}

		case 'X': // flush
			resampler.Reset()
			lastChunk = time.Time{}

		case 'D': // stream disconnect
			resampler.Reset()
			b.closeAudio()
			lastChunk = time.Time{}

		case 'V': // volume raw (0..65536)
			if len(payload) >= 4 && b.onVolume != nil {
				raw := binary.LittleEndian.Uint32(payload[0:4])
				pct := int((uint64(raw)*100 + 32768) / 65536)
				if pct > 100 {
					pct = 100
				}
				b.onVolume(pct)
			}

		case 'P': // S16_LE PCM
			now := time.Now()
			if !lastChunk.IsZero() && now.Sub(lastChunk) > 250*time.Millisecond {
				b.underruns.Add(1)
			}
			lastChunk = now

			b.mu.Lock()
			held := b.held
			b.mu.Unlock()
			if held {
				// Per TECHO5 spec, keep audio.sock open while held so we retain our speaker slot;
				// discard PCM without feeding noise.
				b.drops.Add(1)
				continue
			}

			pcm48 = resampler.Process(payload, pcm48)
			if len(pcm48) == 0 {
				continue
			}
			b.applyGain(pcm48)

			ac, err := b.ensureAudio()
			if err != nil {
				b.drops.Add(1)
				continue
			}
			b.playing.Store(true)

			t0 := time.Now()
			if _, err := ac.Write(pcm48); err != nil {
				b.drops.Add(1)
				b.closeAudio()
				continue
			}
			if time.Since(t0) > 25*time.Millisecond {
				b.waits.Add(1)
			}
			b.bytesOut.Add(uint64(len(pcm48)))
		}
	}
}
