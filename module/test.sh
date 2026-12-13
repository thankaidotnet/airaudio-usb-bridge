#!/bin/sh
# Tests service.sh under each shell given, for example: sh module/test.sh sh dash ksh.
# With no arguments it uses sh. The functions of service.sh run against a fake
# root, with getprop, uname, insmod, sync, sleep and date replaced by stub
# functions and pcm-bridge by a stub script.
set -u
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
[ $# -gt 0 ] || set -- sh
failed=0

cat >"$tmp/stubs.sh" <<'EOS'
getprop() {
  echo "getprop $*" >>"$T/calls"
  n=$(cat "$T/boot-polls")
  if [ "$n" -gt 0 ]; then
    echo $((n - 1)) >"$T/boot-polls"
    echo 0
  else
    echo 1
  fi
}
uname() { cat "$T/release"; }
insmod() {
  echo "insmod $*" >>"$T/calls"
  [ -e "$MARKER" ] && echo "marker held" >>"$T/calls"
  return "$(cat "$T/insmod-code")"
}
sync() {
  if [ -e "$MARKER" ]; then
    echo "sync with marker" >>"$T/calls"
  else
    echo "sync without marker" >>"$T/calls"
  fi
}
sleep() {
  echo "sleep $*" >>"$T/calls"
  # $T/at-backoff names a switch (disable or remove) that the Magisk app
  # sets during the bridge's first back-off, while no bridge runs.
  if [ "$1" = 2 ] && [ -f "$T/at-backoff" ]; then
    touch "$MODDIR/$(cat "$T/at-backoff")"
  fi
  /bin/sleep 0.01
}
date() {
  if [ "$1" = +%s ]; then cat "$T/now"; else echo "2026-12-10 00:00:00"; fi
}
EOS

# The fake pcm-bridge: line N of $T/runs says what start N does. "S CODE
# [remove|settings|...]" runs for S seconds of the stub clock and exits with CODE,
# after creating the remove switch or rewriting the config if asked; "wait" runs until SIGTERM, or gives
# up after about 10 s so that a broken service cannot hang the tests; "slow"
# is below.
mkdir -p "$tmp/bin"
cat >"$tmp/bin/pcm-bridge" <<'EOS'
#!/bin/sh
# The watcher: noted, and it ends after a moment; with $T/watch-forever it
# runs until SIGTERM, as the real one does (gives up after about 10 s).
if [ "${1:-}" = -watch ]; then
  echo "watch $*" >>"$T/calls"
  echo "watcher line" >&2
  if [ -f "$T/watch-forever" ]; then
    trap 'echo "watch TERM" >>"$T/calls"; exit 0' TERM
    i=0
    while [ $i -lt 500 ]; do
      /bin/sleep 0.02
      i=$((i + 1))
    done
    echo "watch gave up" >>"$T/calls"
    exit 3
  fi
  /bin/sleep 0.05
  exit 0
fi
echo "start $*" >>"$T/calls"
n=$(($(cat "$T/starts") + 1))
echo "$n" >"$T/starts"
echo "stderr of start $n" >&2
line=$(sed -n "${n}p" "$T/runs")
# "slow": on SIGTERM it takes its time to end, until $T/let-go exists.
if [ "$line" = slow ]; then
  trap 'echo TERM >>"$T/calls"' TERM
  i=0
  while [ ! -f "$T/let-go" ] && [ $i -lt 500 ]; do
    /bin/sleep 0.02
    i=$((i + 1))
  done
  echo "slow ended" >>"$T/calls"
  exit 0
fi
if [ "$line" = wait ]; then
  trap 'echo TERM >>"$T/calls"; exit 0' TERM
  i=0
  while [ $i -lt 500 ]; do
    /bin/sleep 0.02
    i=$((i + 1))
  done
  exit 3
fi
set -- $line
echo $(($(cat "$T/now") + $1)) >"$T/now"
[ "${3:-}" = remove ] && touch "$T/mod/remove"
# "settings": what the status page does before it exits with 75.
[ "${3:-}" = settings ] && printf 'GADGET=off\n' >"$T/data/config"
# "quit": Go's first lines after a SIGQUIT;
# "rt": the real-time limit's line, as the daemon writes it to stderr;
# "gone": its stderr file vanishes, so that keeping it fails;
# "watched": it ends only once the watcher runs (its pid file is there).
[ "${3:-}" = rt ] && echo "2026/12/12 10:54:17 a real-time thread ran for 500ms without pausing; stopping" >&2
[ "${3:-}" = quit ] && printf 'SIGQUIT: quit\nPC=0x1234 m=5 sigcode=0\n\ngoroutine 7 [running]:\n' >&2
[ "${3:-}" = gone ] && rm -f "$T/data/last-stderr.log"
if [ "${3:-}" = watched ]; then
  i=0
  until [ -s "$T/data/watch.pid" ] || [ $i -ge 250 ]; do
    /bin/sleep 0.02
    i=$((i + 1))
  done
fi
exit "$2"
EOS
chmod +x "$tmp/bin/pcm-bridge"

fresh() { # a new fake root in $T
  T=$tmp/case$((${case_n:-0} + 1))
  case_n=$((${case_n:-0} + 1))
  mkdir -p "$T/data" "$T/mod/bin" "$T/sys/module"
  cp "$tmp/bin/pcm-bridge" "$T/mod/bin/"
  echo "version=v0.0.0" >"$T/mod/module.prop"
  echo 0 >"$T/boot-polls"
  echo 0 >"$T/insmod-code"
  echo 0 >"$T/starts"
  echo 1000 >"$T/now"
  echo "4.14.284-VantomKernel" >"$T/release"
  : >"$T/calls"
  : >"$T/runs"
}

svc() { # run service.sh code in the shell under test, in the fake root
  T=$T PCM_BRIDGE_SERVICE_TEST=1 "$shell" -c '. "$0"; . "$1"; MODDIR=$T/mod; DATA=$T/data; MARKER=$DATA/kmod-loading; SYSMODULE=$T/sys/module; '"$2" \
    "$here/service.sh" "$tmp/stubs.sh"
}

fail() {
  echo "FAIL [$shell] $*"
  failed=1
}

has() { grep -qF -- "$1" "$T/calls"; }
logged() { grep -qF -- "$1" "$T/data/service.log" 2>/dev/null; }
count() { grep -cF -- "$1" "$T/calls"; }

waitfor() { # condition, as a shell command
  i=0
  until eval "$1"; do
    i=$((i + 1))
    [ $i -lt 250 ] || return 1
    /bin/sleep 0.02
  done
}

parse() { # config text ('-' for no file) -> "GADGET ADB REQUESTS"
  fresh
  [ "$1" = - ] || printf '%b' "$1" >"$T/data/config"
  svc "$shell" 'read_config "$DATA/config"; echo "$GADGET $ADB $REQUESTS"'
}

monitors() { # config text -> MONITOR
  fresh
  printf '%b' "$1" >"$T/data/config"
  svc "$shell" 'read_config "$DATA/config"; echo "$MONITOR"'
}

sysrqs() { # config text -> WATCH_SYSRQ
  fresh
  printf '%b' "$1" >"$T/data/config"
  svc "$shell" 'read_config "$DATA/config"; echo "$WATCH_SYSRQ"'
}

waits() { # config text -> WAIT
  fresh
  printf '%b' "$1" >"$T/data/config"
  svc "$shell" 'read_config "$DATA/config"; echo "$WAIT"'
}

expect() { # config text, want
  got=$(parse "$1")
  [ "$got" = "$2" ] || fail "config $(printf '%s' "$1" | od -c | head -n 3 | tr -s ' '): got '$got', want '$2'"
}

for shell in "$@"; do
  # The config whitelist.
  expect - "auto auto 64"
  expect "" "auto auto 64"
  expect "GADGET=uac2\nADB=off\n" "uac2 off 64"
  expect "GADGET=\"uac1spk\"\nADB='keep'\n" "uac1spk keep 64"
  expect "GADGET=uac2\r\nADB=keep\r\n" "uac2 keep 64"
  expect "# comment\n\nADB=keep\nGADGET=off" "off keep 64"
  expect "GADGET=uac2\nGADGET=uac1spk\n" "uac1spk auto 64"
  # The queue depth: 1 to 64, digits only.
  for good in 1 9 10 16 50 59 60 63 64; do
    expect "REQUESTS=$good\n" "auto auto $good"
  done
  expect "REQUESTS=\"32\"\n" "auto auto 32"
  for bad in 0 00 016 65 69 70 99 100 128 256 257 999 -1 +5 3.5 0x10 1e2 abc; do
    expect "REQUESTS=$bad\n" "auto auto 64"
  done
  expect "REQUESTS= 32\nREQUESTS=32 \nREQUESTS=\$(echo 9)\n" "auto auto 64"
  # The wait: 20 to 64, digits only, and no more than the queue holds.
  for good in 20 29 40 59 64; do
    [ "$(waits "WAIT=$good\n")" = "$good" ] || fail "WAIT=$good not read"
  done
  for bad in 0 19 020 65 99 -40 40ms 4e1 abc; do
    [ "$(waits "WAIT=$bad\n")" = "" ] || fail "WAIT=$bad read"
  done
  [ "$(waits "REQUESTS=16\nWAIT=20\n")" = 20 ] || fail "WAIT=20 refused with 16 requests"
  waits "REQUESTS=32\nWAIT=40\n" >"$tmp/wait"
  [ "$(cat "$tmp/wait")" = "" ] || fail "WAIT=40 read with 32 requests"
  logged "WAIT=40 ignored" || fail "a wait beyond the queue not noted"
  [ "$(waits "WAIT=32\nREQUESTS=32\n")" = 32 ] || fail "WAIT=32 refused with 32 requests"
  # Play on this phone: on or off, nothing else; off when unset.
  [ "$(monitors "")" = off ] || fail "MONITOR not off by default"
  [ "$(monitors "MONITOR=on\n")" = on ] || fail "MONITOR=on not read"
  [ "$(monitors "MONITOR=\"on\"\n")" = on ] || fail "MONITOR=\"on\" not read"
  [ "$(monitors "MONITOR=on\nMONITOR=off\n")" = off ] || fail "the last MONITOR line does not win"
  for bad in ON On yes 1 true "on " " on" "on # note" "\$(echo on)" "on;x" onn; do
    [ "$(monitors "MONITOR=$bad\n")" = off ] || fail "MONITOR=$bad read"
  done
  monitors "MONITOR=yes\n" >/dev/null
  logged "config line 1 ignored" || fail "a bad MONITOR line not noted"
  expect "GADGET=uac2 \n ADB=off\nGADGET = off\ngadget=off\nGADGET=UAC2\nGADGET=\"uac2'\n" "auto auto 64"
  expect "GADGET=\$(touch $tmp/ran)\nADB=\`touch $tmp/ran\`\nGADGET=uac2;touch $tmp/ran\nPATH=/nowhere\nGADGET=uac2 # note\n" "auto auto 64"
  [ -e "$tmp/ran" ] && fail "the config file ran a command"
  parse "ADB=keep\nNOPE=1\n" >/dev/null
  logged "config line 2 ignored" || fail "ignored line not noted"
  # The watcher's sysrq request: on or off, on when unset.
  [ "$(sysrqs "")" = on ] || fail "WATCH_SYSRQ not on by default"
  [ "$(sysrqs "WATCH_SYSRQ=off\n")" = off ] || fail "WATCH_SYSRQ=off not read"
  [ "$(sysrqs "WATCH_SYSRQ=\"off\"\r\n")" = off ] || fail "WATCH_SYSRQ=\"off\" with CRLF not read"
  [ "$(sysrqs "WATCH_SYSRQ=off\nWATCH_SYSRQ=on\n")" = on ] || fail "the last WATCH_SYSRQ line does not win"
  sysrqs "WATCH_SYSRQ=off\nWATCH_SYSRQ=on\n" >/dev/null
  [ -f "$T/data/config" ] && ! logged "ignored" || fail "a WATCH_SYSRQ line noted as ignored"
  for bad in OFF 0 no false "off " "off # note"; do
    [ "$(sysrqs "WATCH_SYSRQ=$bad\n")" = on ] || fail "WATCH_SYSRQ=$bad read"
  done

  # The wait for sys.boot_completed.
  fresh
  echo 3 >"$T/boot-polls"
  svc "$shell" wait_boot
  [ "$(count "getprop sys.boot_completed")" = 4 ] && [ "$(count "sleep 2")" = 3 ] ||
    fail "wait_boot: $(tr '\n' ';' <"$T/calls")"

  # load_kmod: exactly this kernel's directory, never the first or a prefix.
  for dir in 0-first 4.14.284 4.14.284-VantomKernel-old 4.14.284-VantomKernel; do
    fresh
    for d in 0-first 4.14.284 4.14.284-VantomKernel-old; do
      mkdir -p "$T/mod/kmod/$d" && : >"$T/mod/kmod/$d/usb_f_uac1spk.ko"
    done
    if [ "$dir" = 4.14.284-VantomKernel ]; then
      mkdir -p "$T/mod/kmod/$dir" && : >"$T/mod/kmod/$dir/usb_f_uac1spk.ko"
    fi
    svc "$shell" load_kmod
    if [ "$dir" = 4.14.284-VantomKernel ]; then
      has "insmod $T/mod/kmod/4.14.284-VantomKernel/usb_f_uac1spk.ko" && [ "$(count insmod)" = 1 ] ||
        fail "load_kmod did not load the exact match: $(tr '\n' ';' <"$T/calls")"
      # Marker written and flushed, then insmod, then marker removed.
      order=$(grep -E '^(sync|insmod|marker)' "$T/calls" | sed 's/^insmod .*/insmod/' | tr '\n' ';')
      [ "$order" = "sync with marker;insmod;marker held;sync without marker;" ] || fail "load order: $order"
      [ -e "$T/data/kmod-loading" ] && fail "marker left after insmod returned"
      logged "loaded the console speaker module" || fail "load not noted"
    elif has insmod; then
      fail "load_kmod loaded without an exact match ($(tr '\n' ';' <"$T/calls"))"
    fi
  done
  fresh
  echo 4.14.284 >"$T/release"
  mkdir -p "$T/mod/kmod/4.14.284-VantomKernel" && : >"$T/mod/kmod/4.14.284-VantomKernel/usb_f_uac1spk.ko"
  svc "$shell" load_kmod
  has insmod && fail "load_kmod loaded a module for a longer kernel name"
  logged "no console speaker module for kernel 4.14.284" || fail "missing module not noted"
  for release in ../x a/b ""; do
    fresh
    echo "$release" >"$T/release"
    svc "$shell" load_kmod
    has insmod && fail "load_kmod loaded for kernel name '$release'"
  done
  # A failed load: noted, marker removed, not fatal.
  fresh
  mkdir -p "$T/mod/kmod/4.14.284-VantomKernel" && : >"$T/mod/kmod/4.14.284-VantomKernel/usb_f_uac1spk.ko"
  echo 1 >"$T/insmod-code"
  svc "$shell" 'load_kmod; echo after' | grep -q after || fail "a failed load stopped the service"
  logged "could not load the console speaker module" || fail "failed load not noted"
  [ -e "$T/data/kmod-loading" ] && fail "marker left after a failed load"
  # No marker, no load: a marker that cannot be written (its directory is a
  # file, which stops root too).
  fresh
  mkdir -p "$T/mod/kmod/4.14.284-VantomKernel" && : >"$T/mod/kmod/4.14.284-VantomKernel/usb_f_uac1spk.ko"
  : >"$T/notadir"
  svc "$shell" 'MARKER=$T/notadir/kmod-loading; load_kmod'
  has insmod && fail "loaded without a marker"
  logged "could not write $T/notadir/kmod-loading" || fail "unwritable marker not noted"
  # A load that never returned: skipped, noted, marker kept.
  mkdir -p "$T/mod/kmod/4.14.284-VantomKernel" && : >"$T/mod/kmod/4.14.284-VantomKernel/usb_f_uac1spk.ko"
  echo 0 >"$T/insmod-code"
  echo 4.14.284-VantomKernel >"$T/data/kmod-loading"
  : >"$T/calls"
  svc "$shell" load_kmod
  has insmod && fail "loaded although the last load never returned"
  [ -e "$T/data/kmod-loading" ] || fail "pending marker removed"
  logged "its last load never finished" || fail "pending marker not noted"
  # Already loaded.
  rm "$T/data/kmod-loading"
  mkdir -p "$T/sys/module/usb_f_uac1spk"
  svc "$shell" load_kmod
  has insmod && fail "loaded a module that is already loaded"

  # Restarts: the back-off doubles to 60 s, starts over after a run of a
  # minute or more, and every start passes the configured settings.
  fresh
  printf '0 1\n0 1\n0 1\n0 1\n0 1\n0 1\n0 1\n100 1\n0 1 remove\n' >"$T/runs"
  printf 'GADGET=uac2\nADB=off\nREQUESTS=48\nWAIT=40\nMONITOR=on\n' >"$T/data/config"
  svc "$shell" run_bridge
  delays=$(grep '^sleep ' "$T/calls" | grep -v '^sleep 5$' | tr '\n' ' ')
  [ "$delays" = "sleep 2 sleep 4 sleep 8 sleep 16 sleep 32 sleep 60 sleep 60 sleep 2 " ] || fail "back-off: $delays"
  [ "$(count "start -gadget uac2 -gadget-adb off -gadget-requests 48 -wait=40ms -wake-lock -log-file $T/data/pcm-bridge.log -kmod-marker $T/data/kmod-loading -config $T/data/config -monitor on -monitor-jar $T/mod/bin/pcm-monitor.jar")" = 9 ] ||
    fail "start arguments: $(grep '^start' "$T/calls" | head -n 1)"
  [ "$(cat "$T/data/last-stderr.log")" = "stderr of start 9" ] && [ "$(cat "$T/data/last-stderr.log.1")" = "stderr of start 8" ] ||
    fail "last-stderr.log not kept as .1"
  logged "module removed in Magisk" || fail "remove not noted"
  # For the watcher: the pid of the last start, and its exit code.
  pid=$(cat "$T/data/pcm-bridge.pid" 2>/dev/null)
  [ -n "$pid" ] && [ "$(cat "$T/data/pcm-bridge.exit" 2>/dev/null)" = "$pid 1" ] ||
    fail "pid and exit files: '$pid', '$(cat "$T/data/pcm-bridge.exit" 2>/dev/null)'"

  # A run ended by a signal (the kernel's kill): noted, and its stderr kept
  # past the next starts' rotation. Codes up to 128 are no signal; 134 is
  # SIGABRT.
  fresh
  printf '0 137\n0 1\n0 128\n0 134\n0 1 remove\n' >"$T/runs"
  svc "$shell" run_bridge
  logged "pcm-bridge was ended by signal 9 (code 137) after 0s; its stderr is kept in killed-stderr.log" || fail "a kill not noted"
  logged "pcm-bridge was ended by signal 6 (code 134)" || fail "an abort (134) not noted"
  [ "$(cat "$T/data/killed-stderr.log" 2>/dev/null)" = "stderr of start 4" ] || fail "the killed run's stderr not kept"
  [ "$(grep -c "ended by signal" "$T/data/service.log")" = 2 ] || fail "an end with code 1 or 128 noted as a signal"
  # Stopped by the limit's soft signal (status 1, its line in stderr): kept
  # too. An ordinary status 1 is not.
  fresh
  printf '0 1 rt\n0 1\n0 1 remove\n' >"$T/runs"
  svc "$shell" run_bridge
  logged "pcm-bridge stopped at the real-time limit (code 1)" || fail "a stop at the real-time limit not noted"
  grep -q "a real-time thread ran for" "$T/data/killed-stderr.log" 2>/dev/null || fail "the limit's stderr not kept"
  [ "$(grep -c "real-time limit" "$T/data/service.log")" = 1 ] || fail "an ordinary status 1 noted as the limit"
  # Stopped by the watcher's SIGQUIT (status 2, Go's lines in stderr): kept
  # too. A status 2 without them is not.
  fresh
  printf '0 2 quit\n0 2\n0 1 quit\n0 1 remove\n' >"$T/runs"
  svc "$shell" run_bridge
  logged "pcm-bridge was stopped by the watcher's SIGQUIT (code 2) after 0s; its stderr is kept in killed-stderr.log" || fail "a SIGQUIT stop not noted"
  grep -q "^SIGQUIT: quit" "$T/data/killed-stderr.log" 2>/dev/null || fail "the SIGQUIT stop's stderr not kept"
  [ "$(grep -c "SIGQUIT" "$T/data/service.log")" = 1 ] || fail "an ordinary status 2, or SIGQUIT's lines with status 1, noted as SIGQUIT"
  # A copy that fails is said so, not claimed.
  fresh
  printf '0 137 gone\n0 1 remove\n' >"$T/runs"
  svc "$shell" run_bridge
  logged "its stderr could not be kept" && ! logged "its stderr is kept" || fail "a failed copy claimed as kept"
  # A kill while switched off in Magisk is the switch's doing: not noted.
  fresh
  printf '0 137 remove\n' >"$T/runs"
  svc "$shell" run_bridge
  logged "ended by signal" && fail "a kill while switched off noted"

  # A settings change on the status page: the bridge saves the config and
  # exits with 75, and is started again at once with it, the back-off
  # starting over.
  fresh
  printf '0 1\n0 75 settings\n0 1 remove\n' >"$T/runs"
  printf 'GADGET=uac2\n' >"$T/data/config"
  svc "$shell" run_bridge
  delays=$(grep '^sleep ' "$T/calls" | grep -v '^sleep 5$' | tr '\n' ' ')
  [ "$delays" = "sleep 2 " ] || fail "restart for new settings: $delays" # none after 75
  [ "$(grep '^start' "$T/calls" | sed -n 3p | cut -d' ' -f1-3)" = "start -gadget off" ] ||
    fail "the restart did not read the new config: $(grep '^start' "$T/calls" | sed -n 3p)"
  logged "stopped to apply new settings" || fail "the settings restart not noted"

  # A loop of settings changes: the bridge starts at most 3 times a minute
  # without waiting, then the back-off applies (bridge/settings.go's
  # restartCode must be the 75 this loop knows).
  fresh
  printf '0 75\n0 75\n0 75\n0 75\n0 75\n0 1 remove\n' >"$T/runs"
  svc "$shell" run_bridge
  delays=$(grep '^sleep ' "$T/calls" | grep -v '^sleep 5$' | tr '\n' ' ')
  [ "$delays" = "sleep 2 sleep 4 sleep 8 " ] || fail "restart loop: $delays"
  logged "started 3 times in the last minute" || fail "the restart limit not noted"
  grep -q 'restartCode = 75$' "$here/../bridge/settings.go" || fail "service.sh and bridge/settings.go disagree on the restart code"

  # The Magisk switch: off stops the bridge with SIGTERM and holds, on
  # starts it again, remove stops it and ends the loop.
  fresh
  printf 'wait\nwait\n' >"$T/runs"
  svc "$shell" run_bridge &
  service=$!
  waitfor '[ "$(cat "$T/starts")" = 1 ]' || fail "bridge not started"
  touch "$T/mod/disable"
  waitfor 'has TERM' || fail "switching off did not stop the bridge"
  /bin/sleep 0.3
  [ "$(cat "$T/starts")" = 1 ] || fail "started again while switched off"
  # It waits, polling every 5 s, rather than spinning.
  [ "$(grep -c 'waits until it is switched on' "$T/data/service.log")" = 1 ] || fail "switch off not noted once"
  has "sleep 5" || fail "no wait while switched off"
  printf 'GADGET=off\n' >"$T/data/config"
  rm "$T/mod/disable"
  waitfor '[ "$(cat "$T/starts")" = 2 ]' || fail "switching on did not start the bridge"
  has "start -gadget off -gadget-adb auto -gadget-requests 64" || fail "settings not read again before a start"
  touch "$T/mod/remove"
  waitfor '! kill -0 $service 2>/dev/null' || {
    fail "remove did not end the loop"
    kill $service 2>/dev/null
  }
  wait $service 2>/dev/null
  [ "$(count TERM)" = 2 ] || fail "remove did not stop the bridge with SIGTERM"
  grep -q '^sleep [0-9]*$' "$T/calls" && grep '^sleep ' "$T/calls" | grep -qv '^sleep 5$' && fail "back-off after a switch"
  # Switched off before the first start: nothing starts until switched on.
  fresh
  printf '0 0 remove\n' >"$T/runs"
  touch "$T/mod/disable"
  svc "$shell" run_bridge &
  service=$!
  /bin/sleep 0.3
  [ "$(cat "$T/starts")" = 0 ] || fail "started while switched off"
  rm "$T/mod/disable"
  waitfor '! kill -0 $service 2>/dev/null' || {
    fail "loop did not end"
    kill $service 2>/dev/null
  }
  wait $service 2>/dev/null
  [ "$(cat "$T/starts")" = 1 ] || fail "not started once switched on"

  # The whole service: boot wait, settings, module, start.
  fresh
  echo 2 >"$T/boot-polls"
  printf 'GADGET=uac2\nADB=keep\n' >"$T/data/config"
  mkdir -p "$T/mod/kmod/4.14.284-VantomKernel" && : >"$T/mod/kmod/4.14.284-VantomKernel/usb_f_uac1spk.ko"
  printf '0 0 remove\n' >"$T/runs"
  svc "$shell" main
  order=$(grep -E '^(getprop|insmod|start)' "$T/calls" | cut -d' ' -f1 | tr '\n' ' ')
  [ "$order" = "getprop getprop getprop insmod start " ] || fail "main order: $order"
  has "start -gadget uac2 -gadget-adb keep -gadget-requests 64 -wake-lock -log-file $T/data/pcm-bridge.log" || fail "main start arguments"
  has "-config $T/data/config -monitor off -monitor-jar $T/mod/bin/pcm-monitor.jar" || fail "main start arguments: monitor off by default"
  # The watcher runs next to the bridge, started again when it ends, its
  # lines in watch.log, until the module is removed.
  waitfor '[ "$(count "watch -watch -watch-dir $T/data -watch-module $T/mod")" -ge 1 ]' || fail "main did not start the watcher"
  grep -q "watcher line" "$T/data/watch.log" 2>/dev/null || fail "the watcher's lines not in watch.log"
  /bin/sleep 0.3
  n=$(count "watch -watch")
  /bin/sleep 0.3
  [ "$(count "watch -watch")" = "$n" ] || fail "the watcher started again after the module was removed"
  # The service starts afresh: no pid, exit or watcher pid file from the
  # last boot, even when it starts no bridge (removed in Magisk).
  fresh
  echo 4242 >"$T/data/pcm-bridge.pid"
  echo "4242 137" >"$T/data/pcm-bridge.exit"
  echo 4243 >"$T/data/watch.pid"
  touch "$T/mod/remove"
  svc "$shell" main
  for f in pcm-bridge.pid pcm-bridge.exit watch.pid; do
    [ -e "$T/data/$f" ] && fail "an old $f was kept"
  done
  # A watcher that never ends by itself, as the real one: switched off in
  # Magisk, it is stopped in the same poll as the bridge, and none starts
  # again while switched off; removed, the loop ends.
  fresh
  touch "$T/watch-forever"
  printf 'wait\nwait\n' >"$T/runs"
  svc "$shell" 'run_watcher & run_bridge' &
  service=$!
  waitfor '[ "$(cat "$T/starts")" = 1 ] && has "watch -watch"' || fail "bridge or watcher not started"
  has "-watch-module $T/mod -watch-sysrq=true" || fail "watcher arguments: $(grep '^watch' "$T/calls" | head -n 1)"
  touch "$T/mod/disable"
  waitfor 'has "watch TERM"' || fail "switching off did not stop the watcher"
  n=$(count "watch -watch")
  /bin/sleep 0.4
  [ "$(count "watch -watch")" = "$n" ] || fail "a watcher started while switched off"
  printf 'WATCH_SYSRQ=off\n' >"$T/data/config"
  rm "$T/mod/disable"
  waitfor '[ "$(count "watch -watch")" -gt '"$n"' ]' || fail "switching on did not start the watcher again"
  has "-watch-sysrq=false" || fail "WATCH_SYSRQ=off not passed to the watcher"
  touch "$T/mod/remove"
  waitfor '! kill -0 $service 2>/dev/null' || {
    fail "remove did not end the bridge and the watcher"
    kill $service 2>/dev/null
  }
  wait $service 2>/dev/null
  waitfor '[ "$(count "watch TERM")" = 2 ]' || fail "remove did not stop the watcher: $(count "watch TERM") stops"
  has "watch gave up" && fail "a watcher ran until it gave up"
  # The poll stops the watcher at once, while the bridge still takes its
  # time to end.
  fresh
  touch "$T/watch-forever"
  printf 'slow\n' >"$T/runs"
  svc "$shell" 'run_watcher & run_bridge' &
  service=$!
  waitfor '[ "$(cat "$T/starts")" = 1 ] && [ -s "$T/data/watch.pid" ]' || fail "slow case: bridge or watcher not started"
  touch "$T/mod/disable"
  waitfor 'has "watch TERM"' || fail "the poll did not stop the watcher while the bridge was ending"
  has "slow ended" && fail "slow case: the bridge ended before the watcher was stopped"
  touch "$T/let-go" "$T/mod/remove"
  waitfor '! kill -0 $service 2>/dev/null' || {
    fail "slow case: remove did not end the loop"
    kill $service 2>/dev/null
  }
  wait $service 2>/dev/null
  # Switched off or removed while no bridge runs (in its back-off), so no
  # poll runs: the loop stops the watcher.
  for switch in disable remove; do
    fresh
    touch "$T/watch-forever"
    echo "$switch" >"$T/at-backoff"
    printf '0 1 watched\n0 0 remove\n' >"$T/runs"
    svc "$shell" 'run_watcher & run_bridge' &
    service=$!
    waitfor 'has "watch TERM"' || fail "the watcher not stopped when the module was switched off ($switch) while no bridge ran"
    [ "$(cat "$T/starts")" = 1 ] || fail "$switch in the back-off: started again"
    touch "$T/mod/remove"
    waitfor '! kill -0 $service 2>/dev/null' || {
      fail "$switch in the back-off: remove did not end the loop"
      kill $service 2>/dev/null
    }
    wait $service 2>/dev/null
  done
  # The module's directory gone (as after an uninstall): the loop ends.
  fresh
  svc "$shell" 'MODDIR=$T/gone; run_watcher' &
  watcher=$!
  waitfor '! kill -0 $watcher 2>/dev/null' || {
    fail "the watcher loop ran on with the module's directory gone"
    kill $watcher 2>/dev/null
  }
  wait $watcher 2>/dev/null
  # Started again while the module stays: a run_watcher alone, removed
  # after a few starts. Its reads of the config note nothing (the bridge's
  # starts do).
  fresh
  printf 'NOPE=1\n' >"$T/data/config"
  svc "$shell" run_watcher &
  watcher=$!
  waitfor '[ "$(count "watch -watch")" -ge 3 ]' || fail "the watcher was not started again after it ended"
  has "sleep 5" || fail "no wait between watcher starts"
  logged "ignored" && fail "the watcher's starts noted the config's ignored lines"
  touch "$T/mod/remove"
  waitfor '! kill -0 $watcher 2>/dev/null' || {
    fail "remove did not end the watcher loop"
    kill $watcher 2>/dev/null
  }
  wait $watcher 2>/dev/null
done
[ $failed = 0 ] && echo "service.sh: ok ($*)"
exit $failed
