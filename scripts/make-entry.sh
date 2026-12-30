#!/usr/bin/env bash
# Generates dist/entry.json for TECHO5 "Install your own add-on" from built dist/ artifacts.
# Usage: ./scripts/make-entry.sh <base-url>
set -euo pipefail

if [ $# -lt 1 ]; then
  echo "usage: $0 <base-url>" >&2
  exit 1
fi

BASE="${1%/}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIST="$ROOT/dist"

BIN="$DIST/techo5-soloist-arm"
RT="$DIST/glibc-armhf.tar.gz"
MAN="$ROOT/addon.json"

for f in "$BIN" "$RT" "$MAN"; do
  [ -f "$f" ] || { echo "missing $f (build first)" >&2; exit 1; }
done

cp "$MAN" "$DIST/addon.json"

sha() { sha256sum "$1" | awk '{print $1}'; }
sz()  { stat -c '%s' "$1"; }

cat > "$DIST/entry.json" <<EOF
{
  "id": "techo5-soloist",
  "name": "Spotify Connect (Soloist)",
  "author": "Chr1s16",
  "summary": "Native Spotify Connect using Spotify's Soloist engine over TECHO5 audio.sock.",
  "repo": "https://github.com/Chr1s16/techo5-addon-soloist",
  "page": "https://github.com/Chr1s16/techo5-addon-soloist#readme",
  "versions": [
    {
      "version": "0.1.0",
      "requires": [
        "files",
        "api1",
        "audio1",
        "nowplaying1",
        "volume1",
        "device1",
        "tmp1",
        "category1",
        "place1"
      ],
      "min_techo5": {
        "dot": "v1.0.107"
      },
      "binaries": {
        "arm": {
          "url": "${BASE}/techo5-soloist-arm",
          "sha256": "$(sha "$BIN")",
          "size": $(sz "$BIN")
        }
      },
      "files": {
        "arm": [
          {
            "name": "glibc-armhf.tar.gz",
            "url": "${BASE}/glibc-armhf.tar.gz",
            "sha256": "$(sha "$RT")",
            "size": $(sz "$RT")
          }
        ]
      },
      "manifest": {
        "url": "${BASE}/addon.json",
        "sha256": "$(sha "$MAN")",
        "size": $(sz "$MAN")
      },
      "ports": [
        {
          "proto": "tcp",
          "port": 7870,
          "why": "Spotify Connect ZeroConf pairing and control"
        }
      ],
      "root": false,
      "memory_mb": 40,
      "disk_mb": 2,
      "tmp_mb": 8,
      "api": 1,
      "capabilities": [
        "settings",
        "entities",
        "commands",
        "audio.play",
        "nowplaying",
        "volume.set",
        "device.state"
      ],
      "commands": [
        "soloist_update",
        "soloist_restart",
        "soloist_status"
      ],
      "entities": [
        "sensor.status",
        "sensor.now_playing",
        "sensor.device_name",
        "sensor.audio_stats",
        "sensor.days_left",
        "sensor.version",
        "button.update",
        "button.restart"
      ],
      "place": "playback"
    }
  ]
}
EOF
echo "Wrote $DIST/entry.json"
