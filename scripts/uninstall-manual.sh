#!/bin/sh
# uninstall-manual.sh - remove an add-on that install-manual.sh placed, the way the setup page's
# Remove does. Run as root from the device's shell.
#
#   sh uninstall-manual.sh [id] [--keep-state] [--no-restart] [--root DIR]
#
# id defaults to techo5-soloist. Without --keep-state the add-on's folder goes completely (settings,
# state and log included). With --keep-state its state/, settings, user id and the kept-own mark stay,
# as Remove with the state kept leaves them, so a later install carries them on.
# The setup page's Remove does the same once the add-on is loaded; this script is for when it is not.
set -u

BB=""
if [ -x /bin/busybox.static ]; then BB=/bin/busybox.static
elif command -v busybox >/dev/null 2>&1; then BB=busybox
fi
ROOT="${TECHO5_ADDONS_ROOT:-/data/techo5-addons}"
HOLD="${TECHO5_HOLD:-/run/techo5/hold}"
PROC="${TECHO5_PROC:-/proc}"

say() { echo "uninstall-manual: $*"; }
die() { echo "uninstall-manual: error: $*" >&2; exit 1; }

ID=""
KEEP=0
RESTART=1
while [ $# -gt 0 ]; do
	case "$1" in
	--keep-state) KEEP=1; shift ;;
	--no-restart) RESTART=0; shift ;;
	--root) [ $# -ge 2 ] || die "--root needs a folder"; ROOT=$2; shift 2 ;;
	-h|--help) sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	-*) die "unknown option $1" ;;
	*) [ -z "$ID" ] || die "one id only"; ID=$1; shift ;;
	esac
done
[ -n "$ID" ] || ID=techo5-soloist
echo "$ID" | grep -Eq '^[a-z][a-z0-9-]{1,39}$' || die "'$ID' is not a valid add-on id"
DIR="$ROOT/$ID"
[ -d "$DIR" ] || { say "$DIR does not exist; nothing to remove"; exit 0; }

daemon_running() {
	for p in "$PROC"/[0-9]*; do
		[ -r "$p/comm" ] || continue
		[ "$(cat "$p/comm")" = echod ] && return 0
	done
	return 1
}

HELD=0
if [ "$RESTART" = 1 ] && [ -d "$(dirname "$HOLD")" ]; then
	touch "$HOLD" || die "cannot create $HOLD"
	HELD=1
	if daemon_running; then
		say "stopping echod (init starts it again once the hold is removed)"
		killall echod 2>/dev/null
		n=0
		while daemon_running && [ $n -lt 30 ]; do sleep 1; n=$((n + 1)); done
		daemon_running && { rm -f "$HOLD"; die "echod did not stop"; }
	fi
fi

# Whatever the add-on's user still runs.
if [ -f "$DIR/uid" ]; then
	u=$(tr -d ' \n\r\t' < "$DIR/uid")
	case "$u" in
	""|*[!0-9]*) ;;
	*)
		if [ "$u" -ge 30000 ] && [ "$u" -le 30999 ] && [ "$(id -u)" = 0 ]; then
			for p in "$PROC"/[0-9]*; do
				[ "$($BB awk '/^Uid:/ { print $2 }' "$p/status" 2>/dev/null)" = "$u" ] && kill -KILL "${p##*/}" 2>/dev/null
			done
		fi ;;
	esac
fi
$BB umount "/run/techo5-addons/$ID/tmp" 2>/dev/null
rm -rf "/run/techo5-addons/$ID"

if [ "$KEEP" = 1 ]; then
	: > "$DIR/kept-own" && chmod 600 "$DIR/kept-own"
	for e in "$DIR"/* "$DIR"/.[!.]* "$DIR"/..?*; do
		[ -e "$e" ] || [ -L "$e" ] || continue
		case "${e##*/}" in
		state|uid|settings.json|uploads|kept-own) ;;
		*) rm -rf "$e" ;;
		esac
	done
	say "removed $ID, kept what it stores in $DIR"
else
	rm -rf "$DIR" || die "cannot remove $DIR"
	say "removed $ID and everything it stored"
fi
rm -rf "$ROOT/.incoming-$ID"
sync

if [ "$HELD" = 1 ]; then
	rm -f "$HOLD"
	say "echod starts again; its add-on firewall rules are rebuilt without $ID"
elif [ "$RESTART" = 0 ]; then
	say "restart echod (or reboot) to finish"
fi
exit 0
