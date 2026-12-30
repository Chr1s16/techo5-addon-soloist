package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Chr1s16/techo5-addon-soloist/internal/addonapi"
	"github.com/Chr1s16/techo5-addon-soloist/internal/audio"
	rt "github.com/Chr1s16/techo5-addon-soloist/internal/runtime"
	"github.com/Chr1s16/techo5-addon-soloist/internal/soloist"
)

const addonVersion = "0.1.0"

func parseConfig(vals map[string]any, fallbackName string) soloist.Config {
	cfg := soloist.Config{
		DeviceName: fallbackName,
		InitVolume: 40,
		VolumeSync: true,
	}
	if vals == nil {
		return cfg
	}
	if s, ok := vals["api_key"].(string); ok {
		cfg.APIKey = strings.TrimSpace(s)
	}
	if s, ok := vals["name"].(string); ok && strings.TrimSpace(s) != "" {
		cfg.DeviceName = strings.TrimSpace(s)
	}
	if cfg.DeviceName == "" {
		cfg.DeviceName = "Echo Spotify"
	}
	if v, ok := vals["volume"].(float64); ok && v >= 0 && v <= 100 {
		cfg.InitVolume = int(v + 0.5)
	}
	if b, ok := vals["volume_sync"].(bool); ok {
		cfg.VolumeSync = b
	}
	if s, ok := vals["download_url"].(string); ok {
		cfg.DownloadURL = strings.TrimSpace(s)
	}
	return cfg
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[techo5-soloist] ")
	log.Printf("techo5-addon-soloist %s", addonVersion)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client, err := addonapi.Dial(ctx, "")
	if err != nil {
		log.Fatalf("connect TECHO5 API: %v", err)
	}
	defer client.Close()

	welcome := client.Welcome()
	log.Printf("connected to TECHO5 (%s/%s) as %s", welcome.Device.Family, welcome.Device.Board, welcome.Addon)

	binDir := os.Getenv(addonapi.EnvBin)
	stateDir := os.Getenv(addonapi.EnvState)
	tmpDir := os.Getenv(addonapi.EnvTmp)
	if stateDir == "" {
		stateDir = "/tmp/techo5-soloist-state"
	}
	if tmpDir == "" {
		tmpDir = "/tmp/techo5-soloist-tmp"
	}

	// TECHO5 mounts TECHO5_ADDON_TMP noexec, so the glibc loader and its libraries
	// must live on the state folder (flash, executable). They are about 2 MB and are
	// unpacked again only when the bundled archive changes.
	rtDir := filepath.Join(stateDir, "rt")
	if binDir != "" {
		archive := filepath.Join(binDir, "glibc-armhf.tar.gz")
		if _, err := os.Stat(archive); err == nil {
			if err := rt.EnsureGlibc(archive, rtDir); err != nil {
				log.Fatalf("extract glibc runtime: %v", err)
			}
			log.Printf("armhf glibc runtime ready in %s", rtDir)
		}
	}

	// The Soloist binary (about 28 MB) runs from a memfd in RAM. The compressed
	// release (about 13 MB) is kept in state when there is room, so a restart or an
	// echod restart still starts Soloist when the CDN is unreachable.
	legacy := filepath.Join(stateDir, "bin")
	if fi, err := os.Stat(filepath.Join(legacy, "soloist")); err == nil && !fi.IsDir() {
		if err := os.RemoveAll(legacy); err == nil {
			log.Printf("removed the unpacked Soloist binary kept on flash by an earlier version")
		}
	}

	paths := rt.Paths{
		Loader:   filepath.Join(rtDir, "lib", "ld-linux-armhf.so.3"),
		LibDir:   filepath.Join(rtDir, "lib"),
		Shim:     filepath.Join(rtDir, "lib", "libpulse.so.0"),
		Archive:  filepath.Join(stateDir, "soloist_arm32.tar.gz"),
		DataDir:  filepath.Join(stateDir, "data"),
		CacheDir: filepath.Join(tmpDir, "cache"),
		ShimSock: filepath.Join(tmpDir, "shim.sock"),
	}

	defaultName := welcome.Device.Name
	if defaultName == "" {
		defaultName = "Echo Spotify"
	}
	cfg := parseConfig(welcome.Settings, defaultName)

	var (
		mu             sync.Mutex
		lastVolFromDev time.Time
		lastVolFromSp  time.Time
		lastStatus     string
		lastNP         string
		lastStats      string
		curCfg         = cfg
	)

	setEntity := func(id string, val any) {
		if err := client.EntitySet(ctx, id, val); err != nil && ctx.Err() == nil {
			log.Printf("entity.set %s: %v", id, err)
		}
	}

	var sup *soloist.Supervisor

	// Volume. With volume_sync on, Spotify's slider and the device volume follow each
	// other. With it off, Spotify's slider only changes the music level, as a software
	// gain in the bridge, and the device volume is left alone.
	bridge := audio.NewBridge(paths.ShimSock, client.AudioSocketPath(), nil)
	spotifyVol := cfg.InitVolume
	bridge.SetSoftVolume(!cfg.VolumeSync, cfg.InitVolume)
	bridge.SetVolumeHandler(func(pct int) {
		mu.Lock()
		spotifyVol = pct
		syncOn := curCfg.VolumeSync
		if !syncOn {
			mu.Unlock()
			bridge.SetSoftVolumePct(pct)
			return
		}
		if time.Since(lastVolFromDev) < 1500*time.Millisecond {
			mu.Unlock()
			return
		}
		lastVolFromSp = time.Now()
		mu.Unlock()
		if err := client.SetVolume(ctx, pct); err != nil && ctx.Err() == nil {
			log.Printf("volume.set %d%%: %v", pct, err)
		}
	})

	sup = soloist.NewSupervisor(paths, cfg, soloist.Callbacks{
		OnStatus: func(st string) {
			mu.Lock()
			if st == lastStatus {
				mu.Unlock()
				return
			}
			lastStatus = st
			mu.Unlock()
			setEntity("status", st)
		},
		OnPlayback: func(pb soloist.PlaybackState) {
			npText := pb.NowPlayingText()
			mu.Lock()
			changed := npText != lastNP
			lastNP = npText
			mu.Unlock()
			if changed {
				setEntity("now_playing", npText)
			}
			status := "ready (idle)"
			if pb.Playing {
				status = "playing"
			} else if pb.Paused {
				status = "paused"
			}
			mu.Lock()
			if status != lastStatus {
				lastStatus = status
				mu.Unlock()
				setEntity("status", status)
			} else {
				mu.Unlock()
			}
			_ = client.NowPlayingSet(ctx, addonapi.NowPlaying{
				Source:   "Spotify",
				Title:    pb.Title,
				Artist:   pb.Artist,
				Album:    pb.Album,
				Playing:  pb.Playing,
				Position: float64(pb.PositionMs) / 1000.0,
				Duration: float64(pb.DurationMs) / 1000.0,
			})
		},
		OnExpiry: func(days int) {
			setEntity("days_left", days)
		},
		OnVersion: func(ver string) {
			setEntity("version", ver)
		},
	})

	// Initial entity states
	setEntity("device_name", cfg.DeviceName)
	setEntity("now_playing", "Idle")
	setEntity("audio_stats", bridge.Stats().Summary())

	go func() {
		if err := bridge.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("audio bridge stopped: %v", err)
		}
	}()

	go sup.Run(ctx)

	// Periodic audio stats sensor update (only publishes when changed)
	go func() {
		tk := time.NewTicker(10 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-tk.C:
				s := bridge.Stats().Summary()
				mu.Lock()
				if s != lastStats {
					lastStats = s
					mu.Unlock()
					setEntity("audio_stats", s)
				} else {
					mu.Unlock()
				}
			case <-ctx.Done():
				return
			}
		}
	}()

	// Event loop
	for {
		select {
		case ev := <-client.Events():
			switch ev.Event {
			case "audio.state":
				var as addonapi.AudioState
				if ev.Decode(&as) == nil {
					bridge.SetHeld(as.Held)
				}

			case "device.state":
				var ds addonapi.DeviceState
				if ev.Decode(&ds) == nil {
					mu.Lock()
					syncOn := curCfg.VolumeSync
					if !syncOn || time.Since(lastVolFromSp) < 1500*time.Millisecond {
						mu.Unlock()
						continue
					}
					lastVolFromDev = time.Now()
					mu.Unlock()
					pct := int(ds.Volume*100 + 0.5)
					if ds.Volume > 1.0 {
						pct = int(ds.Volume + 0.5)
					}
					if ds.SpeakerMuted {
						pct = 0
					}
					go func(p int) { _ = sup.Ctl(ctx, "volume", fmt.Sprintf("%d", p)) }(pct)
				}

			case "settings":
				var se addonapi.SettingsEvent
				if ev.Decode(&se) == nil {
					next := parseConfig(se.Values, defaultName)
					mu.Lock()
					curCfg = next
					sv := spotifyVol
					mu.Unlock()
					bridge.SetSoftVolume(!next.VolumeSync, sv)
					setEntity("device_name", next.DeviceName)
					sup.UpdateConfig(next)
				}

			case "settings.test":
				var se addonapi.SettingsEvent
				if ev.Decode(&se) == nil {
					testCfg := parseConfig(se.Values, defaultName)
					ok := testCfg.APIKey != "" || sup.HasStoredKey()
					msg := fmt.Sprintf("Ready (%s)", testCfg.DeviceName)
					if !ok {
						msg = "Enter a Soloist API key from developer.spotify.com"
					}
					_ = client.SettingsReply(ctx, se.Call, ok, msg)
				}

			case "transport":
				var te addonapi.TransportEvent
				if ev.Decode(&te) == nil {
					go func(t addonapi.TransportEvent) {
						var err error
						switch t.Command {
						case "play":
							err = sup.Ctl(ctx, "play")
						case "pause", "stop":
							err = sup.Ctl(ctx, "pause")
						case "next":
							err = sup.Ctl(ctx, "next")
						case "previous":
							err = sup.Ctl(ctx, "prev")
						}
						_ = client.TransportReply(ctx, t.Call, err == nil)
					}(te)
				}

			case "entity.command":
				var ec addonapi.EntityCommandEvent
				if ev.Decode(&ec) == nil && ec.Press {
					switch ec.ID {
					case "update":
						sup.RequestUpdate()
					case "restart":
						sup.RequestRestart()
					}
				}

			case "command":
				var ce addonapi.CommandEvent
				if ev.Decode(&ce) == nil {
					var text string
					switch ce.Command {
					case "soloist_update":
						sup.RequestUpdate()
						text = "Soloist update started"
					case "soloist_restart":
						sup.RequestRestart()
						text = "Soloist restart requested"
					case "soloist_status":
						mu.Lock()
						text = fmt.Sprintf("status=%s | now=%s | %s", lastStatus, lastNP, bridge.Stats().Summary())
						mu.Unlock()
					}
					if ce.Call != 0 {
						_ = client.CommandReply(ctx, ce.Call, true, text)
					}
				}
			}

		case <-client.Done():
			log.Printf("TECHO5 API socket closed, exiting")
			return
		case <-ctx.Done():
			return
		}
	}
}
