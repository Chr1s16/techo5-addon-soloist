// Package soloist supervises Spotify's Soloist binary via the bundled armhf glibc loader.
package soloist

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	rt "github.com/Chr1s16/techo5-addon-soloist/internal/runtime"
)

const (
	ZeroConfPort  = 7870
	WSPort        = 17871
	ExitExpired   = 10
)

var expiryRe = regexp.MustCompile(`expires in ([0-9]+) day`)

type Config struct {
	DeviceName  string
	APIKey      string
	InitVolume  int
	VolumeSync  bool
	DownloadURL string
}

type Callbacks struct {
	OnStatus   func(status string)
	OnPlayback func(st PlaybackState)
	OnExpiry   func(days int)
	OnVersion  func(ver string)
}

type Supervisor struct {
	paths rt.Paths
	cb    Callbacks

	mu        sync.Mutex
	cfg       Config
	cmd       *exec.Cmd
	traceCmd  *exec.Cmd
	bin       *os.File // Soloist binary in a memfd
	running   bool
	version   string
	daysLeft  int
	playback  PlaybackState
	restartCh chan struct{}
	updateCh  chan struct{}
}

func NewSupervisor(paths rt.Paths, cfg Config, cb Callbacks) *Supervisor {
	return &Supervisor{
		paths:     paths,
		cfg:       cfg,
		cb:        cb,
		daysLeft:  -1,
		playback:  PlaybackState{Volume: -1},
		restartCh: make(chan struct{}, 1),
		updateCh:  make(chan struct{}, 1),
	}
}

func (s *Supervisor) UpdateConfig(cfg Config) {
	s.mu.Lock()
	prev := s.cfg
	s.cfg = cfg
	s.mu.Unlock()

	if cfg.DeviceName != prev.DeviceName || (cfg.APIKey != "" && cfg.APIKey != prev.APIKey) {
		s.RequestRestart()
	}
}

func (s *Supervisor) RequestRestart() {
	select {
	case s.restartCh <- struct{}{}:
	default:
	}
}

func (s *Supervisor) RequestUpdate() {
	select {
	case s.updateCh <- struct{}{}:
	default:
	}
}

func (s *Supervisor) HasBinary() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bin != nil
}

func (s *Supervisor) setBin(f *os.File) {
	s.mu.Lock()
	old := s.bin
	s.bin = f
	s.mu.Unlock()
	if old != nil && old != f {
		old.Close()
	}
}

func (s *Supervisor) binFile() *os.File {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bin
}

func (s *Supervisor) HasStoredKey() bool {
	fi, err := os.Stat(filepath.Join(s.paths.DataDir, "credentials", "api_key"))
	return err == nil && fi.Size() > 0
}

func (s *Supervisor) loaderCmd(ctx context.Context, preload bool, args ...string) *exec.Cmd {
	fullArgs := []string{"--library-path", s.paths.LibDir}
	if preload {
		fullArgs = append(fullArgs, "--preload", s.paths.Shim)
	}
	bin := s.binFile()
	prog := s.paths.Soloist
	if bin != nil {
		// The child inherits the memfd as fd 3 (ExtraFiles[0]).
		prog = "/proc/self/fd/3"
	}
	fullArgs = append(fullArgs, prog)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, s.paths.Loader, fullArgs...)
	if bin != nil {
		cmd.ExtraFiles = []*os.File{bin}
	}
	cmd.Env = []string{
		"HOME=" + s.paths.DataDir,
		"XDG_DATA_HOME=" + s.paths.DataDir,
		"XDG_CACHE_HOME=" + s.paths.CacheDir,
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
		"SSL_CERT_DIR=/etc/ssl/certs",
		"SOLOIST_ZC_PORT=" + strconv.Itoa(ZeroConfPort),
		"SOLOIST_AUDIO_SOCK=" + s.paths.ShimSock,
		"PULSE_SERVER=unix:/nonexistent",
	}
	return cmd
}

// ApplyAPIKey pipes the API key via stdin to "soloist setup-api-key" (never on argv or in logs).
func (s *Supervisor) ApplyAPIKey(ctx context.Context, key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	if err := os.MkdirAll(s.paths.DataDir, 0o700); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(key))
	hash := hex.EncodeToString(sum[:8])
	hashFile := filepath.Join(filepath.Dir(s.paths.DataDir), "key.hash")
	if prev, err := os.ReadFile(hashFile); err == nil && strings.TrimSpace(string(prev)) == hash && s.HasStoredKey() {
		return nil
	}

	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := s.loaderCmd(tctx, false, "setup-api-key", "--data-dir", s.paths.DataDir)
	cmd.Stdin = strings.NewReader(key + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("setup-api-key failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	_ = os.WriteFile(hashFile, []byte(hash + "\n"), 0o600)
	log.Printf("soloist: API key stored (hash %s)", hash[:8])
	return nil
}

func (s *Supervisor) QueryVersion(ctx context.Context) string {
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := s.loaderCmd(tctx, false, "--version").CombinedOutput()
	if err != nil {
		return ""
	}
	ver := strings.TrimSpace(string(out))
	s.mu.Lock()
	s.version = ver
	s.mu.Unlock()
	if s.cb.OnVersion != nil && ver != "" {
		s.cb.OnVersion(ver)
	}
	return ver
}

// Ctl invokes "soloist ctl -w 127.0.0.1:<WSPort> <args...>".
func (s *Supervisor) Ctl(ctx context.Context, args ...string) error {
	if !s.HasBinary() {
		return fmt.Errorf("soloist binary not installed")
	}
	tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	full := append([]string{"ctl", "-w", fmt.Sprintf("127.0.0.1:%d", WSPort)}, args...)
	out, err := s.loaderCmd(tctx, false, full...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("soloist ctl %v: %w (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *Supervisor) emitStatus(st string) {
	if s.cb.OnStatus != nil {
		s.cb.OnStatus(st)
	}
}

// keepArchiveMB is the free space that must remain on the state filesystem after
// the compressed Soloist archive (about 13 MB) is stored. Below it the archive is
// kept only in memory, so a later TECHO5 update is not starved of room. A crumpet
// update has needed about 50 MB.
const keepArchiveMB = 50

func (s *Supervisor) ensureBinary(ctx context.Context, force bool) error {
	if !force && s.HasBinary() {
		return nil
	}
	s.mu.Lock()
	url := s.cfg.DownloadURL
	s.mu.Unlock()

	if !force && !s.HasBinary() {
		if mf, hash, err := rt.LoadArchive(s.paths.Archive); err == nil {
			s.setBin(mf)
			log.Printf("soloist: loaded stored release (sha256 %s...)", hash)
			return nil
		} else if !os.IsNotExist(err) {
			log.Printf("soloist: stored release unusable: %v", err)
		}
	}

	s.emitStatus("downloading Soloist...")
	log.Printf("soloist: downloading arm32 release...")

	// Download into memory: the scratch folder is only a few MB.
	if s.paths.Archive == "" {
		return fmt.Errorf("no archive path")
	}
	blob, err := rt.FetchArchiveBytes(ctx, url)
	if err != nil {
		// CDN unreachable: fall back to the copy stored earlier, if any.
		if mf, hash, lerr := rt.LoadArchive(s.paths.Archive); !force && lerr == nil {
			s.setBin(mf)
			log.Printf("soloist: download failed (%v); using stored release (sha256 %s...)", err, hash)
			s.emitStatus("using stored Soloist (download failed)")
			return nil
		}
		s.emitStatus("download failed: " + err.Error())
		return err
	}
	mf, hash, err := rt.LoadArchiveBytes(blob)
	if err != nil {
		s.emitStatus("download failed: " + err.Error())
		return err
	}
	s.setBin(mf)
	s.storeArchiveBytes(blob)
	blob = nil
	log.Printf("soloist: installed binary (sha256 %s...)", hash)
	s.QueryVersion(ctx)
	return nil
}

// storeArchive keeps the compressed release in state when that leaves enough free
// space, otherwise drops it. The unpacked binary is never written to flash.
// storeArchiveBytes keeps the compressed release in state when that leaves enough free
// space, otherwise drops it. The unpacked binary is never written to flash.
func (s *Supervisor) storeArchiveBytes(blob []byte) {
	dir := filepath.Dir(s.paths.Archive)
	free := rt.FreeMB(dir)
	sizeMB := int64(len(blob)+(1<<20)-1) >> 20
	if fi, err := os.Stat(s.paths.Archive); err == nil {
		free += (fi.Size() + (1 << 20) - 1) >> 20
	}
	if free >= 0 && free-sizeMB < keepArchiveMB {
		log.Printf("soloist: not storing the release on flash (%d MB free, keeping %d MB free)", free, keepArchiveMB)
		return
	}
	tmp := s.paths.Archive + ".tmp"
	if err := os.WriteFile(tmp, blob, 0o600); err != nil {
		os.Remove(tmp)
		log.Printf("soloist: could not store the release: %v", err)
		return
	}
	if err := os.Rename(tmp, s.paths.Archive); err != nil {
		os.Remove(tmp)
		log.Printf("soloist: could not store the release: %v", err)
		return
	}
	log.Printf("soloist: stored compressed release in %s", s.paths.Archive)
}

func (s *Supervisor) stopProcs() {
	s.mu.Lock()
	cmd := s.cmd
	tcmd := s.traceCmd
	s.cmd = nil
	s.traceCmd = nil
	s.running = false
	s.mu.Unlock()

	for _, c := range []*exec.Cmd{tcmd, cmd} {
		if c != nil && c.Process != nil {
			_ = c.Process.Signal(syscall.SIGTERM)
		}
	}
	time.Sleep(300 * time.Millisecond)
	for _, c := range []*exec.Cmd{tcmd, cmd} {
		if c != nil && c.Process != nil {
			_ = c.Process.Kill()
		}
	}
}

// Run supervises Soloist until ctx is canceled.
func (s *Supervisor) Run(ctx context.Context) {
	defer s.stopProcs()
	backoff := 2 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		// Check if an update was requested
		select {
		case <-s.updateCh:
			s.stopProcs()
			if err := s.ensureBinary(ctx, true); err != nil {
				log.Printf("soloist: update failed: %v", err)
			}
		default:
		}

		if err := s.ensureBinary(ctx, false); err != nil {
			log.Printf("soloist: %v", err)
			if !s.waitRetry(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 5*time.Minute)
			continue
		}

		s.QueryVersion(ctx)

		s.mu.Lock()
		cfg := s.cfg
		s.mu.Unlock()

		if cfg.APIKey != "" {
			if err := s.ApplyAPIKey(ctx, cfg.APIKey); err != nil {
				log.Printf("soloist: %v", err)
				s.emitStatus("API key error")
				if !s.waitRetry(ctx, 10*time.Second) {
					return
				}
				continue
			}
		}

		if !s.HasStoredKey() {
			s.emitStatus("waiting for API key in settings")
			if !s.waitRetry(ctx, 5*time.Second) {
				return
			}
			continue
		}

		_ = os.MkdirAll(s.paths.DataDir, 0o700)
		_ = os.MkdirAll(s.paths.CacheDir, 0o755)

		name := cfg.DeviceName
		if name == "" {
			name = "Echo Spotify"
		}
		vol := cfg.InitVolume
		if vol < 0 || vol > 100 {
			vol = 40
		}

		runCtx, cancelRun := context.WithCancel(ctx)
		cmd := s.loaderCmd(runCtx, true,
			"-n", name,
			"-D", s.paths.DataDir,
			"-C", s.paths.CacheDir,
			"-z", "100",
			"-i", strconv.Itoa(vol),
			"-w", fmt.Sprintf("127.0.0.1:%d", WSPort),
		)

		stderr, err := cmd.StderrPipe()
		if err != nil {
			cancelRun()
			if !s.waitRetry(ctx, backoff) {
				return
			}
			continue
		}
		cmd.Stdout = cmd.Stderr

		if err := cmd.Start(); err != nil {
			cancelRun()
			log.Printf("soloist: start failed: %v", err)
			s.emitStatus("start failed")
			if !s.waitRetry(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 2*time.Minute)
			continue
		}

		s.mu.Lock()
		s.cmd = cmd
		s.running = true
		s.mu.Unlock()
		backoff = 2 * time.Second
		s.emitStatus("ready (idle)")
		log.Printf("soloist: started %q (pid %d, zc tcp/%d)", name, cmd.Process.Pid, ZeroConfPort)

		// Read Soloist logs & parse expiry
		go func() {
			sc := bufio.NewScanner(stderr)
			for sc.Scan() {
				line := sc.Text()
				if m := expiryRe.FindStringSubmatch(line); len(m) == 2 {
					if days, err := strconv.Atoi(m[1]); err == nil {
						s.mu.Lock()
						s.daysLeft = days
						s.mu.Unlock()
						if s.cb.OnExpiry != nil {
							s.cb.OnExpiry(days)
						}
					}
				}
				// Redact any accidental key-like token before logging
				log.Printf("soloist: %s", line)
			}
		}()

		// Start trace watcher after WS port comes up
		go s.runTrace(runCtx)

		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd.Wait() }()

		var exitErr error
		select {
		case exitErr = <-waitDone:
			cancelRun()
		case <-s.restartCh:
			log.Printf("soloist: restarting on request")
			cancelRun()
			s.stopProcs()
			<-waitDone
			continue
		case <-s.updateCh:
			log.Printf("soloist: stopping for update")
			cancelRun()
			s.stopProcs()
			<-waitDone
			if err := s.ensureBinary(ctx, true); err != nil {
				log.Printf("soloist: update failed: %v", err)
			}
			continue
		case <-ctx.Done():
			cancelRun()
			s.stopProcs()
			<-waitDone
			return
		}

		s.stopProcs()
		if ctx.Err() != nil {
			return
		}

		if ee, ok := exitErr.(*exec.ExitError); ok && ee.ExitCode() == ExitExpired {
			log.Printf("soloist: build expired (exit 10), renewing automatically")
			s.emitStatus("build expired — downloading update...")
			if err := s.ensureBinary(ctx, true); err != nil {
				log.Printf("soloist: auto-renew failed: %v", err)
				if !s.waitRetry(ctx, 60*time.Second) {
					return
				}
			}
			continue
		}

		log.Printf("soloist: exited (%v), restarting in %s", exitErr, backoff)
		s.emitStatus("restarting...")
		if !s.waitRetry(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, 2*time.Minute)
	}
}

func (s *Supervisor) runTrace(ctx context.Context) {
	select {
	case <-time.After(1500 * time.Millisecond):
	case <-ctx.Done():
		return
	}

	for ctx.Err() == nil {
		cmd := s.loaderCmd(ctx, false, "ctl", "-w", fmt.Sprintf("127.0.0.1:%d", WSPort), "trace")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return
		}
		if err := cmd.Start(); err != nil {
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				return
			}
			continue
		}
		s.mu.Lock()
		s.traceCmd = cmd
		s.mu.Unlock()

		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 256*1024)
		for sc.Scan() {
			s.mu.Lock()
			changed := ParseTraceLine(sc.Text(), &s.playback)
			st := s.playback
			s.mu.Unlock()
			if changed && s.cb.OnPlayback != nil {
				s.cb.OnPlayback(st)
			}
		}
		_ = cmd.Wait()
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

func (s *Supervisor) waitRetry(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-s.restartCh:
		return true
	case <-s.updateCh:
		select {
		case s.updateCh <- struct{}{}:
		default:
		}
		return true
	case <-ctx.Done():
		return false
	}
}
