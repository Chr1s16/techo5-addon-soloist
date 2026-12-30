#!/bin/sh
# install-manual.sh - put a TECHO5 add-on on the device exactly as the add-on manager leaves it after a
# successful install, without going through the setup page's install (and its free-space check, which
# keeps 80 MB free for updates on Dots). Run as root from the device's shell (USB console or SSH).
#
#   sh install-manual.sh <dir | http://host:port[/entry.json]> [--own-url URL] [--no-restart] [--root DIR]
#
# The first argument is a folder holding entry.json, addon.json and the files the entry pins, or the
# http(s) address of that folder (or of its entry.json). Every file is checked against the size and
# sha256 in entry.json before anything is written. Running it again updates the add-on in place and
# keeps its settings, state, user id and on/off switch.
#
# Environment (for testing): TECHO5_ADDONS_ROOT (same as --root), TECHO5_HOLD, TECHO5_PROC.
set -u

BB=""
if [ -x /bin/busybox.static ]; then BB=/bin/busybox.static
elif command -v busybox >/dev/null 2>&1; then BB=busybox
fi
ROOT="${TECHO5_ADDONS_ROOT:-/data/techo5-addons}"
HOLD="${TECHO5_HOLD:-/run/techo5/hold}"
PROC="${TECHO5_PROC:-/proc}"
ARCH=arm
FIRST_UID=30000
LAST_UID=30999

say() { echo "install-manual: $*"; }
die() { echo "install-manual: error: $*" >&2; cleanup; exit 1; }

WORK=""
HELD=0
cleanup() {
	[ -n "$WORK" ] && rm -rf "$WORK"
	if [ "$HELD" = 1 ]; then rm -f "$HOLD"; HELD=0; fi
}
trap 'cleanup' EXIT
trap 'cleanup; exit 1' INT TERM HUP

usage() {
	sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
}

SRC=""
OWN_URL=""
RESTART=1
while [ $# -gt 0 ]; do
	case "$1" in
	--own-url) [ $# -ge 2 ] || usage; OWN_URL=$2; shift 2 ;;
	--own-url=*) OWN_URL=${1#--own-url=}; shift ;;
	--no-restart) RESTART=0; shift ;;
	--root) [ $# -ge 2 ] || usage; ROOT=$2; shift 2 ;;
	--root=*) ROOT=${1#--root=}; shift ;;
	-h|--help) usage ;;
	-*) echo "unknown option $1" >&2; usage ;;
	*) [ -z "$SRC" ] || usage; SRC=$1; shift ;;
	esac
done

SELF_DIR=$(dirname "$0")
[ -n "$SRC" ] || SRC=$SELF_DIR

# ---------------------------------------------------------------- tools
sha256_of() { $BB sha256sum "$1" | cut -d' ' -f1; }
size_of() { $BB wc -c < "$1" | tr -d ' '; }

fetch() { # fetch <url> <to>
	if command -v wget >/dev/null 2>&1 || [ -n "$BB" ]; then
		$BB wget -q -O "$2" "$1" && return 0
	fi
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "$2" "$1" && return 0
	fi
	return 1
}

# ---------------------------------------------------------------- JSON
# Flattens JSON to lines "<path>\t<type>\t<value>" (see the awk program below).
WORK=$(mktemp -d /tmp/install-manual.XXXXXX) || { echo "cannot make a temporary folder" >&2; exit 1; }
cat > "$WORK/jsonflat.awk" <<'AWK'
BEGIN { RS = "\1"; getline doc; pos = 1; n = length(doc); parse_value(""); }
function err(msg) { print "json: " msg " at byte " pos > "/dev/stderr"; exit 3 }
function peek(   c) {
  while (pos <= n) { c = substr(doc, pos, 1); if (c == " " || c == "\t" || c == "\n" || c == "\r") pos++; else return c }
  return ""
}
function parse_value(path,   c) {
  c = peek()
  if (c == "{") parse_object(path)
  else if (c == "[") parse_array(path)
  else if (c == "\"") emit(path, "s", parse_string())
  else parse_literal(path)
}
function parse_object(path,   key, c) {
  pos++
  if (peek() == "}") { pos++; return }
  while (1) {
    if (peek() != "\"") err("expected a key")
    key = parse_string()
    if (peek() != ":") err("expected ':'")
    pos++
    parse_value(path "." key)
    c = peek()
    if (c == ",") { pos++; continue }
    if (c == "}") { pos++; return }
    err("expected ',' or '}'")
  }
}
function parse_array(path,   i, c) {
  pos++; i = 0
  if (peek() == "]") { pos++; return }
  while (1) {
    parse_value(path "[" i "]")
    i++
    c = peek()
    if (c == ",") { pos++; continue }
    if (c == "]") { pos++; return }
    err("expected ',' or ']'")
  }
}
function parse_string(   out, c, e, hex) {
  pos++; out = ""
  while (pos <= n) {
    c = substr(doc, pos, 1); pos++
    if (c == "\"") return out
    if (c == "\\") {
      e = substr(doc, pos, 1); pos++
      if (e == "n") out = out "\\n"
      else if (e == "t") out = out "\\t"
      else if (e == "r") out = out "\\r"
      else if (e == "\\") out = out "\\\\"
      else if (e == "u") { hex = substr(doc, pos, 4); pos += 4; out = out (hex == "002f" ? "/" : "?") }
      else out = out e
      continue
    }
    out = out c
  }
  err("unterminated string")
}
function parse_literal(path,   start, lit) {
  start = pos
  while (pos <= n && substr(doc, pos, 1) ~ /[-+0-9.eEtrufalsn]/) pos++
  lit = substr(doc, start, pos - start)
  if (lit == "true" || lit == "false") emit(path, "b", lit)
  else if (lit == "null") emit(path, "z", lit)
  else if (lit ~ /^-?[0-9]/) emit(path, "n", lit)
  else err("unexpected '" lit "'")
}
function emit(path, type, value) { print path "\t" type "\t" value }
AWK

flatten() { # flatten <json file> <out>
	$BB awk -f "$WORK/jsonflat.awk" "$1" > "$2" || die "$1 is not valid JSON"
}
jget() { # jget <flat> <path> -> value (empty if absent)
	$BB awk -F '\t' -v p="$2" '$1 == p { print $3; exit }' "$1"
}
jhas() { $BB awk -F '\t' -v p="$2" '$1 == p { f = 1 } END { exit !f }' "$1"; }
jlist() { # jlist <flat> <path> -> values of <path>[0], <path>[1], ... one per line
	$BB awk -F '\t' -v p="$2" 'index($1, p "[") == 1 { rest = substr($1, length(p) + 2); if (rest ~ /^[0-9]+\]$/) print $3 }' "$1"
}
jcount() { jlist "$1" "$2" | $BB wc -l | tr -d ' '; }
# Extra files are objects: count <path>[i].name.
jcount_named() { $BB awk -F '\t' -v p="$2" 'index($1, p "[") == 1 { rest = substr($1, length(p) + 2); if (rest ~ /^[0-9]+\]\.name$/) n++ } END { print n + 0 }' "$1"; }

# JSON string literal from a flattened (already escaped) value.
jstr() { printf '"'; printf '%s' "$1" | sed 's/"/\\"/g'; printf '"'; }
# Undo the flattening escapes for use as a shell value (URLs, names).
unflat() { printf '%s' "$1" | sed 's/\\n/ /g; s/\\t/ /g; s/\\r//g'; }

json_array_of_strings() { # json_array_of_strings <flat> <path> -> ["a", "b"] or nothing when empty
	vals=$(jlist "$1" "$2")
	[ -n "$vals" ] || return 0
	printf '['
	first=1
	printf '%s\n' "$vals" | while IFS= read -r v; do
		[ $first = 1 ] || printf ', '
		first=0
		jstr "$v"
	done
	printf ']'
}

# ---------------------------------------------------------------- source
case "$SRC" in
http://*|https://*)
	BASE=$SRC
	case "$BASE" in */entry.json) BASE=${BASE%/entry.json} ;; esac
	BASE=${BASE%/}
	[ -n "$OWN_URL" ] || OWN_URL="$BASE/entry.json"
	say "downloading entry.json from $BASE"
	fetch "$BASE/entry.json" "$WORK/entry.json" || die "cannot download $BASE/entry.json"
	;;
*)
	[ -d "$SRC" ] || die "$SRC is neither a folder nor an http(s) address"
	[ -f "$SRC/entry.json" ] || die "$SRC has no entry.json"
	cp "$SRC/entry.json" "$WORK/entry.json" || die "cannot read $SRC/entry.json"
	;;
esac
flatten "$WORK/entry.json" "$WORK/entry.flat"
E="$WORK/entry.flat"

ID=$(jget "$E" .id)
echo "$ID" | grep -Eq '^[a-z][a-z0-9-]{1,39}$' || die "the entry's id '$ID' is not a valid add-on id"
NAME=$(jget "$E" .name)
AUTHOR=$(jget "$E" .author)

# The newest version listed in the entry that has a build for this processor.
NV=$($BB awk -F '\t' '$1 ~ /^\.versions\[[0-9]+\]\.version$/ { n++ } END { print n + 0 }' "$E")
[ "$NV" -gt 0 ] || die "the entry lists no versions"
VI=-1
i=0
while [ $i -lt "$NV" ]; do
	if jhas "$E" ".versions[$i].binaries.$ARCH.sha256" && [ "$(jget "$E" ".versions[$i].withdrawn")" != "true" ]; then
		VI=$i
	fi
	i=$((i + 1))
done
[ "$VI" -ge 0 ] || die "the entry has no $ARCH build"
V=".versions[$VI]"
VERSION=$(jget "$E" "$V.version")
[ "$(jget "$E" "$V.root")" = "true" ] && die "the entry asks to run as root; an add-on of your own never does"

# ---------------------------------------------------------------- files
get_file() { # get_file <url> <name> <to>
	case "$SRC" in
	http://*|https://*)
		url=$1
		# Plain http on the same server as the entry: take the file from there by name, so a stale
		# address inside the entry does not matter.
		case "$BASE" in http://*) url="$BASE/$2" ;; esac
		say "downloading $2"
		fetch "$url" "$3" || die "cannot download $url"
		;;
	*)
		[ -f "$SRC/$2" ] || die "$SRC has no $2"
		cp "$SRC/$2" "$3" || die "cannot read $SRC/$2"
		;;
	esac
}
check_file() { # check_file <path> <sha256> <size> <what>
	[ -n "$2" ] || die "the entry gives no sha256 for $4"
	got=$(sha256_of "$1")
	[ "$got" = "$2" ] || die "$4 does not match the entry's sha256 (got $got, expected $2)"
	if [ -n "$3" ]; then
		sz=$(size_of "$1")
		[ "$sz" = "$3" ] || die "$4 is $sz bytes, the entry says $3"
	fi
	say "$4 matches the entry (sha256 $2)"
}
base_name() { b=${1%%\?*}; b=${b%/}; printf '%s' "${b##*/}"; }

MURL=$(jget "$E" "$V.manifest.url")
[ -n "$MURL" ] || die "the entry does not pin addon.json (manifest)"
get_file "$MURL" "$(base_name "$MURL")" "$WORK/addon.json"
check_file "$WORK/addon.json" "$(jget "$E" "$V.manifest.sha256")" "$(jget "$E" "$V.manifest.size")" "addon.json"
flatten "$WORK/addon.json" "$WORK/manifest.flat"
M="$WORK/manifest.flat"
[ "$(jget "$M" .id)" = "$ID" ] || die "addon.json is for '$(jget "$M" .id)', not '$ID'"
[ "$(jget "$M" .version)" = "$VERSION" ] || die "addon.json is version '$(jget "$M" .version)', the entry says '$VERSION'"
[ "$(jget "$M" .root)" = "true" ] && die "addon.json asks to run as root; an add-on of your own never does"
PROG=$(jget "$M" .command[0])
case "$PROG" in ""|*/*|.*|*[[:space:]]*) die "addon.json's command '$PROG' is not a plain program name" ;; esac

BURL=$(jget "$E" "$V.binaries.$ARCH.url")
get_file "$BURL" "$(base_name "$BURL")" "$WORK/$PROG"
check_file "$WORK/$PROG" "$(jget "$E" "$V.binaries.$ARCH.sha256")" "$(jget "$E" "$V.binaries.$ARCH.size")" "the program ($PROG)"

mkdir -p "$WORK/bin" || die "cannot make a staging folder"
NF=$(jcount_named "$E" "$V.files.$ARCH")
k=0
EXTRA=""
while [ $k -lt "$NF" ]; do
	F="$V.files.$ARCH[$k]"
	fname=$(jget "$E" "$F.name")
	case "$fname" in ""|*/*|.|..) die "extra file name '$fname' is not a plain name" ;; esac
	get_file "$(jget "$E" "$F.url")" "$fname" "$WORK/bin/$fname"
	check_file "$WORK/bin/$fname" "$(jget "$E" "$F.sha256")" "$(jget "$E" "$F.size")" "extra file $fname"
	EXTRA="$EXTRA $fname"
	k=$((k + 1))
done
# Every extra file addon.json names must be pinned, and the other way round.
for f in $(jlist "$M" .files); do
	case " $EXTRA " in *" $f "*) ;; *) die "addon.json names the extra file $f, which the entry does not pin" ;; esac
done

# ---------------------------------------------------------------- room (no update reserve)
NEED_KB=$(( ($(size_of "$WORK/$PROG") + $(size_of "$WORK/addon.json") + 1023) / 1024 + 2048 ))
for f in $EXTRA; do NEED_KB=$((NEED_KB + ($(size_of "$WORK/bin/$f") + 1023) / 1024)); done
mkdir -p "$ROOT" || die "cannot make $ROOT"
FREE_KB=$(df -Pk "$ROOT" 2>/dev/null | $BB awk 'NR == 2 { print $4 }')
if [ -n "$FREE_KB" ] && [ "$FREE_KB" -lt "$NEED_KB" ]; then
	die "needs about $((NEED_KB / 1024 + 1)) MB and only $((FREE_KB / 1024)) MB is free on $ROOT"
fi

# ---------------------------------------------------------------- stop the daemon while files change
daemon_running() {
	for p in "$PROC"/[0-9]*; do
		[ -r "$p/comm" ] || continue
		[ "$(cat "$p/comm")" = echod ] && return 0
	done
	return 1
}
hold_daemon() {
	[ "$RESTART" = 1 ] || return 0
	[ -d "$(dirname "$HOLD")" ] || { say "no $(dirname "$HOLD"): the daemon is not held; reboot to load the add-on"; RESTART=0; return 0; }
	touch "$HOLD" || die "cannot create $HOLD"
	HELD=1
	if daemon_running; then
		say "stopping echod (init starts it again once the hold is removed)"
		killall echod 2>/dev/null || $BB killall echod 2>/dev/null
		n=0
		while daemon_running && [ $n -lt 30 ]; do sleep 1; n=$((n + 1)); done
		daemon_running && die "echod did not stop"
	fi
}
release_daemon() {
	[ "$HELD" = 1 ] || return 0
	rm -f "$HOLD"
	HELD=0
	say "echod starts again and loads the add-ons"
}

# ---------------------------------------------------------------- user id (manager.go allocUID)
valid_uid() { case "$1" in ""|*[!0-9]*) return 1 ;; esac; [ "$1" -ge "$FIRST_UID" ] && [ "$1" -le "$2" ]; }
alloc_uid() {
	DIR=$1
	if [ -f "$DIR/uid" ]; then
		u=$(tr -d ' \n\r\t' < "$DIR/uid")
		if valid_uid "$u" "$LAST_UID"; then echo "$u"; return 0; fi
	fi
	next=$FIRST_UID
	if [ -f "$ROOT/next-uid" ]; then
		u=$(tr -d ' \n\r\t' < "$ROOT/next-uid")
		valid_uid "$u" $((LAST_UID + 1)) && next=$u
	fi
	for f in "$ROOT"/*/uid; do
		[ -f "$f" ] || continue
		u=$(tr -d ' \n\r\t' < "$f")
		if valid_uid "$u" "$LAST_UID" && [ "$u" -ge "$next" ]; then next=$((u + 1)); fi
	done
	[ "$next" -le "$LAST_UID" ] || die "no user id left for another add-on"
	echo "$((next + 1))" > "$ROOT/next-uid" || die "cannot write $ROOT/next-uid"
	chmod 644 "$ROOT/next-uid"
	echo "$next"
}

# ---------------------------------------------------------------- record (installed.json)
rec_field() { # rec_field <record> <key>  (top-level string/number/bool, flattened)
	jget "$1" ".$2"
}
build_agreed() {
	printf '{\n    "ports": '
	np=$($BB awk -F '\t' -v p="$V.ports" 'index($1, p "[") == 1 { rest = substr($1, length(p) + 2); if (rest ~ /^[0-9]+\]\.proto$/) n++ } END { print n + 0 }' "$E")
	if [ "$np" = 0 ]; then
		printf 'null'
	else
		printf '['
		k=0
		while [ $k -lt "$np" ]; do
			P="$V.ports[$k]"
			[ $k = 0 ] || printf ','
			printf '\n      {\n        "proto": %s' "$(jstr "$(jget "$E" "$P.proto")")"
			for fld in port from to; do
				jhas "$E" "$P.$fld" && printf ',\n        "%s": %s' "$fld" "$(jget "$E" "$P.$fld")"
			done
			jhas "$E" "$P.why" && printf ',\n        "why": %s' "$(jstr "$(jget "$E" "$P.why")")"
			printf '\n      }'
			k=$((k + 1))
		done
		printf '\n    ]'
	fi
	printf ',\n    "root": false'
	if [ "$NF" -gt 0 ]; then
		printf ',\n    "files": ['
		k=0
		while [ $k -lt "$NF" ]; do
			[ $k = 0 ] || printf ','
			printf '\n      {\n        "name": %s,\n        "sha256": %s\n      }' \
				"$(jstr "$(jget "$E" "$V.files.$ARCH[$k].name")")" "$(jstr "$(jget "$E" "$V.files.$ARCH[$k].sha256")")"
			k=$((k + 1))
		done
		printf '\n    ]'
	fi
	for fld in capabilities commands entities ha_read ha_call; do
		a=$(json_array_of_strings "$E" "$V.$fld")
		[ -n "$a" ] && printf ',\n    "%s": %s' "$fld" "$a"
	done
	printf '\n  }'
}

# ---------------------------------------------------------------- place
DIR="$ROOT/$ID"
STAGE="$ROOT/.incoming-$ID"
rm -rf "$STAGE"
mkdir -p "$STAGE/bin" || die "cannot make $STAGE"
mv "$WORK/$PROG" "$STAGE/bin/$PROG" || die "cannot stage the program"
for f in $EXTRA; do mv "$WORK/bin/$f" "$STAGE/bin/$f" || die "cannot stage $f"; done
cp "$WORK/addon.json" "$STAGE/addon.json" || die "cannot stage addon.json"

hold_daemon

chmod 755 "$ROOT"
mkdir -p "$DIR" || die "cannot make $DIR"

OLD_REC=""
if [ -f "$DIR/installed.json" ]; then
	if $BB awk -f "$WORK/jsonflat.awk" "$DIR/installed.json" > "$WORK/old.flat" 2>/dev/null; then OLD_REC="$WORK/old.flat"; fi
fi
UID_N=$(alloc_uid "$DIR")
NOW=$(date -u +%Y-%m-%dT%H:%M:%SZ)
ENABLED=true
INSTALLED_AT=$NOW
AGREED_AT=$NOW
if [ -n "$OLD_REC" ]; then
	[ "$(rec_field "$OLD_REC" enabled)" = "false" ] && ENABLED=false
	t=$(rec_field "$OLD_REC" installed_at); [ -n "$t" ] && INSTALLED_AT=$t
	if [ "$(rec_field "$OLD_REC" version)" = "$VERSION" ]; then
		t=$(rec_field "$OLD_REC" agreed_at); [ -n "$t" ] && AGREED_AT=$t
	fi
	OLD_VERSION=$(rec_field "$OLD_REC" version)
	say "$ID $OLD_VERSION is installed already; replacing it with $VERSION (user $UID_N, settings and state kept)"
	if [ -n "$OLD_VERSION" ] && [ "$OLD_VERSION" != "$VERSION" ]; then
		newer=$($BB awk -v a="$OLD_VERSION" -v b="$VERSION" 'BEGIN {
			sub(/^v/, "", a); sub(/^v/, "", b)
			na = split(a, x, "."); nb = split(b, y, ".")
			n = (na > nb) ? na : nb
			for (i = 1; i <= n; i++) {
				xi = (i <= na) ? x[i] + 0 : 0; yi = (i <= nb) ? y[i] + 0 : 0
				if (xi > yi) { print "yes"; exit }
				if (xi < yi) { print "no"; exit }
			}
			print "no"
		}')
		[ "$newer" = "yes" ] && say "note: this is a downgrade from $OLD_VERSION to $VERSION; it is installed in place"
	fi
fi
if [ -z "$OWN_URL" ] && [ -n "$OLD_REC" ]; then OWN_URL=$(rec_field "$OLD_REC" own_url); fi

# Swap bin and addon.json in, keeping the previous ones until everything is written.
rm -rf "$DIR/.manual-old"
mkdir -p "$DIR/.manual-old"
[ -e "$DIR/bin" ] && mv "$DIR/bin" "$DIR/.manual-old/bin"
[ -e "$DIR/addon.json" ] && mv "$DIR/addon.json" "$DIR/.manual-old/addon.json"
mv "$STAGE/bin" "$DIR/bin" || die "cannot put bin in place"
mv "$STAGE/addon.json" "$DIR/addon.json" || die "cannot put addon.json in place"
rm -rf "$STAGE" "$DIR/.new" "$DIR/.old"
printf '%s\n' "$UID_N" > "$DIR/uid" || die "cannot write uid"
chmod 644 "$DIR/uid"
rm -f "$DIR/kept-own"

chmod 755 "$DIR" "$DIR/bin"
chmod 755 "$DIR/bin/$PROG"
chmod 644 "$DIR/addon.json"
for f in $EXTRA; do chmod 644 "$DIR/bin/$f"; done
mkdir -p "$DIR/state"
chmod 700 "$DIR/state"
if [ "$(id -u)" = 0 ]; then
	chown "$UID_N:$UID_N" "$DIR/state" || die "cannot hand state/ to user $UID_N"
else
	say "not root: state/ not handed to user $UID_N"
fi

DISK_MB=$(jget "$E" "$V.disk_mb"); [ -n "$DISK_MB" ] || DISK_MB=0
PLACE=$(jget "$E" "$V.place")
{
	printf '{\n'
	printf '  "id": %s,\n' "$(jstr "$ID")"
	printf '  "version": %s,\n' "$(jstr "$VERSION")"
	printf '  "name": %s,\n' "$(jstr "$NAME")"
	printf '  "author": %s,\n' "$(jstr "$AUTHOR")"
	printf '  "arch": "%s",\n' "$ARCH"
	printf '  "uid": %s,\n' "$UID_N"
	printf '  "enabled": %s,\n' "$ENABLED"
	printf '  "agreed": %s,\n' "$(build_agreed)"
	printf '  "agreed_at": "%s",\n' "$AGREED_AT"
	printf '  "installed_at": "%s"' "$INSTALLED_AT"
	[ "$DISK_MB" != 0 ] && printf ',\n  "disk_mb": %s' "$DISK_MB"
	REQ=$(json_array_of_strings "$E" "$V.requires")
	[ -n "$REQ" ] && printf ',\n  "requires": %s' "$REQ"
	[ -n "$PLACE" ] && printf ',\n  "place": %s' "$(jstr "$PLACE")"
	printf ',\n  "own": true'
	[ -n "$OWN_URL" ] && printf ',\n  "own_url": %s' "$(jstr "$OWN_URL")"
	printf '\n}\n'
} > "$DIR/installed.json.new" || die "cannot write the record"
mv "$DIR/installed.json.new" "$DIR/installed.json"
chmod 600 "$DIR/installed.json"
rm -rf "$DIR/.manual-old"
sync

say "installed $NAME $VERSION in $DIR as user $UID_N"
ls -la "$DIR" "$DIR/bin"
release_daemon
if [ "$RESTART" = 0 ]; then
	say "restart echod (or reboot) to load it"
fi
say "then open the setup page: Add-ons shows $NAME"
exit 0
