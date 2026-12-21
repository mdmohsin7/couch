#!/bin/sh
# couch installer: run as root on a rooted LG webOS TV (Homebrew Channel SSH).
#
#   curl -fsSL https://raw.githubusercontent.com/mdmohsin7/couch/main/install.sh | sh
#
# Options (environment variables):
#   COUCH_HOME=/home/root/couch   where to install (needs ~80 MB free)
#   COUCH_REGION=living-room      this TV's region name
#   COUCH_AUTOSTART=1             start couch when the TV boots (Homebrew Channel init.d)
#   COUCH_DASHBOARD=1             install the on-screen dashboard app
#   COUCH_RELEASE=<url>           where couchd and the dashboard are downloaded from
#   COUCH_BIN=/path/couchd        use a local couchd instead of downloading
#   COUCH_IPK=/path/app.ipk       use a local dashboard package instead of downloading
#
# Undo everything: $COUCH_HOME/couch.sh uninstall
set -eu

REPO="${COUCH_REPO:-mdmohsin7/couch}"
RELEASE="${COUCH_RELEASE:-https://github.com/$REPO/releases/latest/download}"
H="${COUCH_HOME:-/home/root/couch}"
REGION="${COUCH_REGION:-living-room}"
AUTOSTART="${COUCH_AUTOSTART:-1}"
DASHBOARD="${COUCH_DASHBOARD:-1}"
ALPINE_MIRROR="${COUCH_ALPINE_MIRROR:-https://dl-cdn.alpinelinux.org/alpine}"

say() { printf '\033[1mcouch\033[0m %s\n' "$*"; }
die() { printf '\033[31mcouch: %s\033[0m\n' "$*" >&2; exit 1; }
fetch() { # url dest
  if command -v curl >/dev/null 2>&1; then curl -fsSL --retry 2 -o "$2" "$1"; else wget -q -O "$2" "$1"; fi
}

[ "$(id -u)" = 0 ] || die "run this as root on the TV (ssh root@<tv-ip>)"
[ -e /var/run/webos ] || [ -d /usr/palm ] || [ -f /etc/starfish-release ] || say "warning: this doesn't look like webOS; continuing anyway"

# --- what kind of TV is this ---
case "$(uname -m)" in
  armv7*|armv8l|aarch64) ;;  # 64-bit TV kernels still run 32-bit ARM programs
  *) die "unsupported CPU $(uname -m); couch needs an ARM TV" ;;
esac
ALPINE_ARCH="${COUCH_ALPINE_ARCH:-armv7}"  # every webOS userland checked so far is 32-bit ARM
KVER=$(uname -r)
if grep -qw overlay /proc/filesystems || grep -qw overlayfs /proc/filesystems; then MODE=overlay; else MODE=bind; fi
say "tv: kernel $KVER, $(grep -c ^processor /proc/cpuinfo) cores, $(awk '/MemTotal/{printf "%d MB", $2/1024}' /proc/meminfo) ram, $MODE mode"
for c in memory cpu cpuacct freezer; do
  [ -d /sys/fs/cgroup/$c ] || die "this TV has no '$c' cgroup; couch can't limit sandboxes here"
done

mkdir -p "$H"
FREE=$(df -k "$H" | awk 'NR==2{print int($4/1024)}')
[ "$FREE" -ge 80 ] || die "only $FREE MB free in $H; couch needs about 80 MB (set COUCH_HOME to install elsewhere)"
say "installing into $H ($FREE MB free)"

# --- stop an older couch if one is running ---
[ -x "$H/couch.sh" ] && "$H/couch.sh" stop >/dev/null 2>&1 || true

# --- couchd ---
if [ -n "${COUCH_BIN:-}" ]; then cp "$COUCH_BIN" "$H/couchd.new"; else fetch "$RELEASE/couchd-linux-arm" "$H/couchd.new"; fi
chmod 755 "$H/couchd.new" && mv "$H/couchd.new" "$H/couchd"
"$H/couchd" version >/dev/null 2>&1 || die "couchd doesn't run on this TV"

# --- base image: Alpine + Python, shared read-only by every sandbox ---
if [ ! -x "$H/base/usr/bin/python3" ]; then
  T=/tmp/couch-install; rm -rf "$T"; mkdir -p "$T"
  fetch "$ALPINE_MIRROR/latest-stable/releases/$ALPINE_ARCH/latest-releases.yaml" "$T/rel.yaml"
  FILE=$(awk '/file: alpine-minirootfs/{print $2; exit}' "$T/rel.yaml")
  SUM=$(awk '/file: alpine-minirootfs/{f=1} f&&/sha256:/{print $2; exit}' "$T/rel.yaml")
  VER=$(echo "$FILE" | sed -n 's/alpine-minirootfs-\([0-9.]*\)-.*/\1/p')
  BRANCH=v$(echo "$VER" | cut -d. -f1-2)
  [ -n "$FILE" ] && [ -n "$SUM" ] || die "couldn't read Alpine's release list"
  say "downloading Alpine $VER ($ALPINE_ARCH)"
  fetch "$ALPINE_MIRROR/$BRANCH/releases/$ALPINE_ARCH/$FILE" "$T/rootfs.tgz"
  echo "$SUM  $T/rootfs.tgz" | sha256sum -c - >/dev/null 2>&1 || die "Alpine download failed its checksum"
  rm -rf "$H/base.new"; mkdir -p "$H/base.new"
  tar xzf "$T/rootfs.tgz" -C "$H/base.new"
  B="$H/base.new"
  cp /etc/resolv.conf "$B/etc/resolv.conf"
  mkdir -p "$B/proc" "$B/dev"
  for n in "null c 1 3" "zero c 1 5" "random c 1 8" "urandom c 1 9"; do set -- $n; [ -e "$B/dev/$1" ] || mknod -m 666 "$B/dev/$1" $2 $3 $4; done
  mount -t proc proc "$B/proc"
  say "installing Python into the base image"
  if ! chroot "$B" /bin/sh -c "apk add -q --no-cache python3 >/dev/null"; then umount "$B/proc"; die "apk couldn't install python3 (network?)"; fi
  umount "$B/proc"
  rm -rf "$B/var/cache/apk/"* "$B"/usr/lib/python3*/test
  rm -rf "$H/base"; mv "$B" "$H/base"; rm -rf "$T"
fi
say "base image: $(du -sh "$H/base" | cut -f1)"

# --- token and config ---
if [ ! -s "$H/token" ]; then
  head -c 32 /dev/urandom | base64 | tr -d '/+=\n' | cut -c1-32 > "$H/token"
fi
chmod 600 "$H/token"
[ -f "$H/config.json" ] || printf '{\n  "region": "%s"\n}\n' "$REGION" > "$H/config.json"

# --- control script ---
cat > "$H/couch.sh" <<'CTL'
#!/bin/sh
# couch control: start | stop | restart | status | uninstall
H=$(cd "$(dirname "$0")" && pwd)
PID=/tmp/couch/couchd.pid
LOG=/tmp/couch/couchd.log
mkdir -p /tmp/couch
running() { [ -f $PID ] && kill -0 "$(cat $PID)" 2>/dev/null; }
case "${1:-}" in
start)
  running && { echo "couchd already running (pid $(cat $PID))"; exit 0; }
  nohup "$H/couchd" >>$LOG 2>&1 </dev/null &
  echo $! > $PID; sleep 1
  running && echo "couchd running (pid $(cat $PID))" || { echo "couchd failed to start:"; tail -5 $LOG; exit 1; } ;;
stop)
  running && kill "$(cat $PID)"; rm -f $PID; echo "couchd stopped (sandboxes keep running until the TV restarts)" ;;
restart) "$0" stop >/dev/null; sleep 1; "$0" start ;;
status)
  running && echo "couchd running (pid $(cat $PID))" || echo "couchd not running"
  echo "installed in $H ($(du -sh "$H" | cut -f1))"; tail -3 $LOG 2>/dev/null ;;
uninstall)
  "$0" stop >/dev/null 2>&1
  for c in memory cpu cpuacct freezer; do
    for g in /sys/fs/cgroup/$c/couch/*/; do
      [ -d "$g" ] || continue
      [ $c = freezer ] && echo THAWED > "$g/freezer.state" 2>/dev/null
      for p in $(cat "$g/cgroup.procs" 2>/dev/null); do kill -9 "$p" 2>/dev/null; done
    done
  done
  sleep 1
  grep -o ' /tmp/couch/sb/[^ ]*' /proc/mounts | sort -r | while read m; do umount -l "$m" 2>/dev/null; done
  for c in memory cpu cpuacct freezer; do rmdir /sys/fs/cgroup/$c/couch/*/ /sys/fs/cgroup/$c/couch 2>/dev/null; done
  rm -f /var/lib/webosbrew/init.d/90-couch
  luna-send -n 1 luna://com.webos.appInstallService/dev/remove '{"id":"org.local.couch"}' >/dev/null 2>&1 || true
  rm -rf /tmp/couch "$H"
  echo "couch removed" ;;
*) echo "usage: $0 start|stop|restart|status|uninstall" ;;
esac
CTL
chmod 755 "$H/couch.sh"

# --- start on boot (Homebrew Channel runs /var/lib/webosbrew/init.d/*) ---
if [ "$AUTOSTART" = 1 ] && [ -d /var/lib/webosbrew ]; then
  mkdir -p /var/lib/webosbrew/init.d
  printf '#!/bin/sh\n# couch: start the sandbox daemon at boot\n"%s/couch.sh" start >/dev/null 2>&1 &\n' "$H" > /var/lib/webosbrew/init.d/90-couch
  chmod 755 /var/lib/webosbrew/init.d/90-couch
  say "will start when the TV boots"
fi

# --- dashboard app ---
if [ "$DASHBOARD" = 1 ]; then
  IPK=/tmp/couch-dashboard.ipk
  if [ -n "${COUCH_IPK:-}" ]; then cp "$COUCH_IPK" $IPK; else fetch "$RELEASE/org.local.couch.ipk" $IPK || IPK=; fi
  if [ -n "$IPK" ]; then
    LOGF=/tmp/couch-dashboard.log
    luna-send -w 90000 -i luna://com.webos.appInstallService/dev/install "{\"id\":\"com.ares.defaultName\",\"ipkUrl\":\"$IPK\",\"subscribe\":true}" >$LOGF 2>&1 &
    LP=$!; i=0
    while [ $i -lt 90 ]; do grep -qE '"statusValue":30|installed|failed|errorText' $LOGF 2>/dev/null && break; sleep 1; i=$((i+1)); done
    kill $LP 2>/dev/null || true
    if grep -qE '"statusValue":30|installed' $LOGF; then say "dashboard app installed (open \"couch\" from the TV's apps)"; else say "couldn't install the dashboard app; couch works without it"; fi
    rm -f $IPK $LOGF
  fi
fi

"$H/couch.sh" start >/dev/null || die "couchd didn't start; see /tmp/couch/couchd.log"
IP=$(ip -4 addr 2>/dev/null | awk '/inet /&&$2!~/^127/{sub("/.*","",$2); print $2; exit}')
say "region $REGION is up."
echo
echo "  on your computer:"
echo "    couch connect ${IP:-<tv-ip>}"
echo "    couch new"
echo
echo "  remove it any time: $H/couch.sh uninstall"
