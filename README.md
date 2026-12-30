# techo5-addon-soloist

Native **Spotify Connect** add-on for [TECHO5](https://github.com/HuskerMinion/techo5) on Echo devices, powered by Spotify's **Soloist** engine. Audio goes straight to TECHO5's add-on audio API (`audio.sock`), with no PulseAudio daemon and no chroot.

## Spotify's Soloist and your API key

Neither Spotify's Soloist binary nor any Spotify API key is included here. When the add-on starts, it downloads the official `arm32` Soloist release from Spotify's CDN into memory. You enter your own Soloist API key from [developer.spotify.com](https://developer.spotify.com) in the add-on's settings on the TECHO5 setup page. The key is passed to Soloist on standard input and is never logged.

## Features

- Runs unprivileged (`root: false`), starts on boot, and stays installed across official TECHO5 updates.
- Bundles a minimal armhf glibc runtime (`glibc-armhf.tar.gz`, about 1 MB compressed) and a small `libpulse.so.0` shim, so Soloist can run on TECHO5's system.
- 48 kHz audio over `audio.sock`: cubic resampling from 44.1 kHz, socket backpressure, and TECHO5 `audio.state` hold handling (voice turns, alarms, calls, AirPlay).
- Volume: with **Sync volume with device** on, Spotify's slider and the Echo's volume follow each other. With it off, Spotify's slider changes only the music level, through a smooth software gain (cubic curve, ramped to avoid clicks), and the device volume is left alone.
- Play, pause, next and previous from TECHO5, and Now Playing metadata.
- Renews Soloist automatically when a build expires (exit code 10), or on demand with **Update Soloist**.

## Resource budget

| | |
|---|---|
| `memory_mb` | 40 |
| `tmp_mb` | 8 (RAM scratch folder) |
| Flash | about 4 MB for the add-on itself, plus about 2 MB for the unpacked glibc runtime in its state folder |

TECHO5 starts an add-on only when `memory_mb + tmp_mb + 100` is at most the memory available. The Soloist binary (about 28 MB) runs from memory. Its compressed release (about 13 MB) is kept in the state folder only when at least 50 MB would stay free afterwards, so it does not take room a TECHO5 update needs.

## Install from the setup page

1. Open the Echo's TECHO5 setup page (hold Action and approve access).
2. Under **Add-ons → Install your own add-on**, enter:
   ```
   https://github.com/Chr1s16/techo5-addon-soloist/releases/download/v0.1.0/entry.json
   ```
3. Click **Look at it**, review the requested port (`tcp/7870`) and capabilities, tick the confirmation box, and click **Install**.
4. On the **Spotify Connect (Soloist)** card, paste your Soloist API key, set the name if you want, and click **Save**. Then press **Start** if it is not running.

On small Dots the setup page can refuse this install because of its free-space check. See the next section.

## Install on low-storage Dots (crumpet)

On an Echo Dot 3rd gen 2019 (crumpet), `system_b` is about 119 MiB. TECHO5 keeps 80 MB free for updates when it installs or updates an add-on from the setup page, so the setup page can refuse this add-on even though it needs only a few MB. That check runs only for setup-page installs and updates. At every start the daemon runs whatever is in `/data/techo5-addons/<id>/` like any installed add-on.

`install-manual.sh` writes the add-on there exactly as the manager would after a successful install. It runs as root over SSH (or the USB console) and needs only busybox. It checks every file against the size and sha256 in `entry.json`, writes the manager's layout, modes and user id, and restarts `echod` so it loads the add-on, without a reboot.

In the device's root shell:

```sh
wget -O /tmp/install-manual.sh https://github.com/Chr1s16/techo5-addon-soloist/releases/download/v0.1.0/install-manual.sh && sh /tmp/install-manual.sh https://github.com/Chr1s16/techo5-addon-soloist/releases/download/v0.1.0
```

If the device cannot reach GitHub, download the release files on a computer, serve that folder on your network (for example `python3 -m http.server 8765 --directory <folder>`), and use that address instead:

```sh
wget -O /tmp/install-manual.sh http://<YOUR_PC_LAN_IP>:8765/install-manual.sh && sh /tmp/install-manual.sh http://<YOUR_PC_LAN_IP>:8765
```

Running the script again replaces the installed version in place, including with an older version, and keeps the user id, settings and state. It prints a note when the replacement is a downgrade.

Afterwards the **Spotify Connect (Soloist)** card is on the setup page and in Home Assistant, as after a normal install. Enter the Soloist API key there.

This is not a supported TECHO5 install path: the setup page did not show its consent screen.

## Settings

| Setting | Type | Description |
|---|---|---|
| `api_key` | secret | Soloist API key from `developer.spotify.com`. Empty keeps the stored key. |
| `name` | string | Name shown in Spotify Connect. Empty uses the Echo's name. |
| `volume` | number (0–100) | Start volume when Soloist starts (default 40). |
| `volume_sync` | bool | On: Spotify's slider and the Echo's volume stay in sync (default). Off: Spotify's slider changes only the music level, and the Echo's volume is not changed. |
| `download_url` | string | Optional URL for the Soloist arm32 tarball. Empty uses Spotify's CDN. |

## Home Assistant entities

Placed on the `playback` page.

| Entity | Kind | Description |
|---|---|---|
| `sensor.status` | text | Status such as `ready (idle)`, `playing`, `paused`, `downloading Soloist...` |
| `sensor.now_playing` | text | Current track, or `Idle` |
| `sensor.device_name` | text, diagnostic | Spotify Connect device name |
| `sensor.audio_stats` | text, diagnostic | Sample rate and underrun, wait and drop counters |
| `sensor.days_left` | number, diagnostic | Days until the Soloist build expires |
| `sensor.version` | text, diagnostic | Soloist version |
| `button.update` | button, config | Download the latest Soloist build |
| `button.restart` | button, config | Restart Soloist |

Commands: `soloist_update`, `soloist_restart`, `soloist_status`.

## Uninstall

Click **Remove** on the add-on's card on the setup page. Tick the option to delete its state if you also want to remove the stored Soloist credentials.

From the device's root shell, `uninstall-manual.sh` does the same:

```sh
wget -O /tmp/uninstall-manual.sh https://github.com/Chr1s16/techo5-addon-soloist/releases/download/v0.1.0/uninstall-manual.sh && sh /tmp/uninstall-manual.sh
```

Add `--keep-state` to keep the stored credentials and settings.

## Known limits

- On crumpet, **Update** on the setup page runs the same free-space check as install and is refused by the 80 MB reserve. To update or change version, run `install-manual.sh` again with the new release.
- Soloist cannot set an audio cache smaller than 100 MB, and the scratch folder is 8 MB, so Soloist streams instead of caching audio.
- If Spotify's CDN cannot be reached at start and no compressed release was stored, Soloist keeps retrying until the download works.
- **Check for update** on the card reads the entry address recorded at install. If that address cannot be reached, the card reports it; the add-on keeps running.

## Building

```sh
make all        # ARMv7 program, libpulse shim, glibc runtime archive
make upx        # optional: compress the program with UPX
make test       # go vet and go test
./scripts/make-entry.sh https://github.com/Chr1s16/techo5-addon-soloist/releases/download/v0.1.0
```

## License

MIT License. See [LICENSE](LICENSE).
