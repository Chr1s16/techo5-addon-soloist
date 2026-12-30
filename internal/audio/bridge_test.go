package audio

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestResampler48kPassThrough(t *testing.T) {
	r := NewResampler(48000, 2)
	in := make([]byte, 400)
	for i := range in {
		in[i] = byte(i)
	}
	out := r.Process(in, nil)
	if len(out) != len(in) {
		t.Fatalf("got %d bytes, want %d", len(out), len(in))
	}
	for i := range in {
		if out[i] != in[i] {
			t.Fatalf("mismatch at %d", i)
		}
	}
}

func TestResampler44100To48000Ratio(t *testing.T) {
	r := NewResampler(44100, 2)
	totalInFrames := 44100
	var totalOutBytes int
	var out []byte
	buf := make([]byte, 1024*4)
	for f := 0; f < totalInFrames; f += 1024 {
		n := 1024
		if f+n > totalInFrames {
			n = totalInFrames - f
		}
		chunk := buf[:n*4]
		for i := 0; i < n; i++ {
			v := int16(math.Sin(2*math.Pi*440*float64(f+i)/44100.0) * 16000)
			binary.LittleEndian.PutUint16(chunk[i*4:i*4+2], uint16(v))
			binary.LittleEndian.PutUint16(chunk[i*4+2:i*4+4], uint16(v))
		}
		out = r.Process(chunk, out)
		totalOutBytes += len(out)
	}
	gotFrames := totalOutBytes / 4
	if gotFrames < 47980 || gotFrames > 48020 {
		t.Fatalf("resampled frames = %d, want ~48000", gotFrames)
	}
}

func sendShimFrame(t *testing.T, c net.Conn, typ byte, payload []byte) {
	t.Helper()
	var hdr [8]byte
	hdr[0] = typ
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	if _, err := c.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	if len(payload) > 0 {
		if _, err := c.Write(payload); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBridgeEndToEndFakeAudioSock(t *testing.T) {
	dir := t.TempDir()
	shimSock := filepath.Join(dir, "shim.sock")
	audioSock := filepath.Join(dir, "audio.sock")

	aln, err := net.Listen("unix", audioSock)
	if err != nil {
		t.Fatal(err)
	}
	defer aln.Close()

	var received atomic.Int64
	go func() {
		for {
			c, err := aln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				n, _ := io.Copy(io.Discard, conn)
				received.Add(n)
			}(c)
		}
	}()

	var gotVol atomic.Int32
	gotVol.Store(-1)
	b := NewBridge(shimSock, audioSock, func(pct int) {
		gotVol.Store(int32(pct))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)

	var sc net.Conn
	for i := 0; i < 40; i++ {
		sc, err = net.Dial("unix", shimSock)
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial shim.sock: %v", err)
	}
	defer sc.Close()

	fmtPl := make([]byte, 8)
	binary.LittleEndian.PutUint32(fmtPl[0:4], 44100)
	binary.LittleEndian.PutUint16(fmtPl[4:6], 2)
	binary.LittleEndian.PutUint16(fmtPl[6:8], 1)
	sendShimFrame(t, sc, 'F', fmtPl)

	volPl := make([]byte, 4)
	binary.LittleEndian.PutUint32(volPl, 32768)
	sendShimFrame(t, sc, 'V', volPl)

	sendShimFrame(t, sc, 'C', []byte{0})
	pcm := make([]byte, 4410*4)
	sendShimFrame(t, sc, 'P', pcm)

	time.Sleep(60 * time.Millisecond)
	b.SetHeld(true)
	sendShimFrame(t, sc, 'P', pcm)
	time.Sleep(40 * time.Millisecond)
	b.SetHeld(false)

	sendShimFrame(t, sc, 'D', nil)
	time.Sleep(60 * time.Millisecond)

	if v := gotVol.Load(); v != 50 {
		t.Fatalf("volume callback got %d, want 50", v)
	}
	if rec := received.Load(); rec < 18000 {
		t.Fatalf("audio.sock received %d bytes, want >=18000", rec)
	}
	st := b.Stats()
	if st.Drops < 1 {
		t.Fatalf("expected >=1 drop while held, got %d", st.Drops)
	}
}
