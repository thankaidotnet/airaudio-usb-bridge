#!/system/bin/sh
# Magisk late-start service: once Android has booted, load the console
# speaker module if this zip has one for exactly this kernel, then keep
# pcm-bridge running. Switching the module off in Magisk stops the bridge
# within about 5 seconds and switching it on starts it again; removing the
# module stops it for good. Logs and settings are in /data/adb/pcm-bridge.

MODDIR=${0%/*}
DATA=/data/adb/pcm-bridge
MARKER=$DATA/kmod-loading
SYSMODULE=/sys/module
POLL=5

note() {
  log=$DATA/service.log
  if [ -n "$(find "$log" -size +64k 2>/dev/null)" ]; then
    mv -f "$log" "$log.1"
  fi
  echo "$(date '+%Y-%m-%d %H:%M:%S') $*" >>"$log"
}

# read_config FILE sets GADGET, ADB, REQUESTS, WAIT, MONITOR and WATCH_SYSRQ. Only these keys
# with these values are taken; every other line is ignored and noted. The file
# is never run.
read_config() {
  GADGET=auto
  ADB=auto
  REQUESTS=64
  WAIT=
  MONITOR=off
  WATCH_SYSRQ=on
  [ -f "$1" ] || return 0
  n=0
  cr=$(printf '\r')
  while IFS= read -r line || [ -n "$line" ]; do
    n=$((n + 1))
    line=${line%"$cr"}
    case $line in
    '' | '#'*) continue ;;
    esac
    key=${line%%=*}
    value=${line#*=}
    case $value in
    \"*\")
      value=${value#\"}
      value=${value%\"}
      ;;
    \'*\')
      value=${value#\'}
      value=${value%\'}
      ;;
    esac
    case "$key=$value" in
    GADGET=auto | GADGET=uac1spk | GADGET=uac2 | GADGET=off) GADGET=$value ;;
    ADB=auto | ADB=keep | ADB=off) ADB=$value ;;
    # 1 to 64, digits only, no leading zero: the most the gadget's driver
    # takes at the daemon's 5 ms periods (maxRequests in bridge/main.go).
    REQUESTS=[1-9] | REQUESTS=[1-5][0-9] | REQUESTS=6[0-4]) REQUESTS=$value ;;
    # Milliseconds the stream may fall behind while late sound can still
    # arrive (-wait): 20 to 64, digits only; unset leaves the daemon's 40.
    WAIT=[2-5][0-9] | WAIT=6[0-4]) WAIT=$value ;;
    # Play on this phone; the status page switches it without a restart
    # and saves it here.
    MONITOR=on | MONITOR=off) MONITOR=$value ;;
    # The watcher's request for every processor's backtrace when a daemon
    # thread spins (run_watcher).
    WATCH_SYSRQ=on | WATCH_SYSRQ=off) WATCH_SYSRQ=$value ;;
    *) note "config line $n ignored: only GADGET=auto|uac1spk|uac2|off, ADB=auto|keep|off, REQUESTS=1 to 64, WAIT=20 to 64, MONITOR=on|off and WATCH_SYSRQ=on|off are read" ;;
    esac
  done <"$1"
  # Waiting longer than the queue holds is refused by the daemon.
  if [ -n "$WAIT" ] && [ "$WAIT" -gt 20 ] && [ "$WAIT" -gt "$REQUESTS" ]; then
    note "WAIT=$WAIT ignored: more than the $REQUESTS ms the queue holds"
    WAIT=
  fi
}

wait_boot() {
  until [ "$(getprop sys.boot_completed)" = 1 ]; do
    sleep 2
  done
}

# load_kmod loads the console speaker module built for exactly this kernel.
# A marker is written and flushed before insmod and removed when it returns;
# if it cannot be written, there is no load. If the marker is still there at
# the next start, that load never returned and may have taken the phone
# down: the load is skipped until the marker is deleted or the module is
# installed again, and the bridge's status page says so.
load_kmod() {
  release=$(uname -r)
  case $release in
  '' | */* | .*)
    note "unusual kernel name; console speaker module not loaded"
    return 0
    ;;
  esac
  ko=$MODDIR/kmod/$release/usb_f_uac1spk.ko
  if [ ! -f "$ko" ]; then
    note "no console speaker module for kernel $release in this zip"
  elif [ -e "$MARKER" ]; then
    note "console speaker module not loaded: its last load never finished and may have taken the phone down. Delete $MARKER or install the module again to try again."
  elif [ -d "$SYSMODULE/usb_f_uac1spk" ]; then
    note "console speaker module already loaded"
  elif ! (echo "$release" >"$MARKER") 2>/dev/null; then
    note "console speaker module not loaded: could not write $MARKER"
  else
    sync
    if out=$(insmod "$ko" 2>&1); then
      note "loaded the console speaker module for kernel $release"
    else
      note "could not load the console speaker module: $out"
    fi
    rm -f "$MARKER"
    sync
  fi
}

switched_off() {
  [ -f "$MODDIR/disable" ] || [ -f "$MODDIR/remove" ]
}

# watch_switch PID stops the bridge with SIGTERM, so that it puts USB back,
# and the watcher, once the module is switched off or removed in Magisk.
watch_switch() {
  while sleep "$POLL"; do
    if switched_off; then
      kill -TERM "$1" 2>/dev/null
      stop_watcher
      return 0
    fi
  done
}

# stop_watcher ends the running watcher (run_watcher), if there is one.
stop_watcher() {
  wpid=$(cat "$DATA/watch.pid" 2>/dev/null)
  [ -n "$wpid" ] && kill -TERM "$wpid" 2>/dev/null
}

run_bridge() {
  delay=2
  recent= # start times within the last minute
  waited=0 # the last stop already waited out the back-off
  while :; do
    if [ -f "$MODDIR/remove" ]; then
      note "module removed in Magisk; the bridge stays stopped"
      stop_watcher
      return 0
    fi
    if [ -f "$MODDIR/disable" ]; then
      note "module switched off in Magisk; the bridge waits until it is switched on"
      stop_watcher
      while [ -f "$MODDIR/disable" ] && [ ! -f "$MODDIR/remove" ]; do
        sleep "$POLL"
      done
      delay=2
      continue
    fi
    if [ -f "$DATA/last-stderr.log" ]; then
      mv -f "$DATA/last-stderr.log" "$DATA/last-stderr.log.1"
    fi
    # Whatever made the bridge stop, it starts at most 3 times a minute
    # without waiting: enough for a person to change a setting twice in a
    # row, and a loop of changes cannot keep USB flapping.
    now=$(date +%s)
    kept=
    n=0
    for t in $recent; do
      if [ $((now - t)) -lt 60 ]; then
        kept="$kept $t"
        n=$((n + 1))
      fi
    done
    recent=$kept
    if [ "$n" -ge 3 ] && [ "$waited" = 0 ]; then
      note "pcm-bridge started $n times in the last minute; waiting ${delay}s"
      sleep "$delay"
      delay=$((delay * 2))
      [ "$delay" -gt 60 ] && delay=60
    fi
    recent="$recent $(date +%s)"
    waited=0
    read_config "$DATA/config"
    wait=
    [ -z "$WAIT" ] || wait="-wait=${WAIT}ms"
    note "starting pcm-bridge -gadget $GADGET -gadget-adb $ADB -gadget-requests $REQUESTS $wait -monitor $MONITOR"
    started=$(date +%s)
    # $wait is empty or one word of digits and letters. The player for
    # -monitor is shown as not available when the zip has none.
    "$MODDIR/bin/pcm-bridge" -gadget "$GADGET" -gadget-adb "$ADB" -gadget-requests "$REQUESTS" $wait -wake-lock \
      -log-file "$DATA/pcm-bridge.log" -kmod-marker "$MARKER" -config "$DATA/config" \
      -monitor "$MONITOR" -monitor-jar "$MODDIR/bin/pcm-monitor.jar" </dev/null >/dev/null 2>"$DATA/last-stderr.log" &
    pid=$!
    # For the watcher (run_watcher): which pid to watch.
    echo "$pid" >"$DATA/pcm-bridge.pid"
    watch_switch "$pid" &
    watcher=$!
    wait "$pid"
    code=$?
    # For the watcher: the exit code of that pid.
    echo "$pid $code" >"$DATA/pcm-bridge.exit"
    kill "$watcher" 2>/dev/null
    wait "$watcher" 2>/dev/null
    ran=$(($(date +%s) - started))
    # Ended by a signal (status above 128), as the kernel's kill at the
    # real-time limit's hard stop, or stopped by the limit's soft signal (its
    # line is in stderr): keep what it wrote to stderr (the limit's line and
    # the goroutines), which the next starts would rotate away.
    # Stopped by the watcher's SIGQUIT (Go's status 2, its goroutines in
    # stderr, the one that spun first): kept the same way.
    why=
    if ! switched_off; then
      if [ "$code" -gt 128 ]; then
        why="was ended by signal $((code - 128)) (code $code)"
      elif grep -q "a real-time thread ran for" "$DATA/last-stderr.log" 2>/dev/null; then
        why="stopped at the real-time limit (code $code)"
      elif [ "$code" = 2 ] && grep -q "^SIGQUIT: quit" "$DATA/last-stderr.log" 2>/dev/null; then
        why="was stopped by the watcher's SIGQUIT (code 2)"
      fi
    fi
    if [ -n "$why" ]; then
      if cp -f "$DATA/last-stderr.log" "$DATA/killed-stderr.log" 2>/dev/null; then
        note "pcm-bridge $why after ${ran}s; its stderr is kept in killed-stderr.log"
      else
        note "pcm-bridge $why after ${ran}s; its stderr could not be kept"
      fi
    fi
    if switched_off; then
      note "pcm-bridge stopped with code $code: switched off in Magisk"
      continue
    fi
    # 75 (restartCode in bridge/settings.go): the settings were changed on
    # the status page and saved in the config file; start again now with
    # them, without the back-off unless it started too often (above).
    if [ "$code" = 75 ]; then
      note "pcm-bridge stopped to apply new settings; starting again"
      continue
    fi
    # A run of a minute or more is no crash loop: start over quickly.
    [ "$ran" -ge 60 ] && delay=2
    note "pcm-bridge stopped with code $code after ${ran}s; starting again in ${delay}s"
    sleep "$delay"
    waited=1
    delay=$((delay * 2))
    [ "$delay" -gt 60 ] && delay=60
  done
}

# run_watcher keeps one watcher running next to the bridge: pcm-bridge
# -watch (bridge/watch.go), a separate process that saves what a daemon
# thread that spins was doing, in $DATA/watch-*.log. One that ends is started
# again after $POLL seconds; one that finds another watcher running ends at
# once and is tried again then. Its own lines go to watch.log (64 KiB, then
# watch.log.1). While the module is switched off in Magisk none runs: the
# watcher ends by itself within 0.1 s of the switch (-watch-module), and the
# poll that stops the bridge stops it too (watch_switch, stop_watcher), as
# does run_bridge's loop when the switch comes while no bridge runs. It
# stops for good once the module is removed, or its directory is gone. The
# bridge does not depend on it.
run_watcher() {
  while [ -d "$MODDIR" ] && [ ! -f "$MODDIR/remove" ]; do
    if [ -f "$MODDIR/disable" ]; then
      sleep "$POLL"
      continue
    fi
    if [ -n "$(find "$DATA/watch.log" -size +64k 2>/dev/null)" ]; then
      mv -f "$DATA/watch.log" "$DATA/watch.log.1"
    fi
    # WATCH_SYSRQ by the same rule as the bridge's settings (read_config),
    # without noting the ignored lines a second time.
    sysrq=$(
      note() { :; }
      read_config "$DATA/config"
      if [ "$WATCH_SYSRQ" = off ]; then echo false; else echo true; fi
    )
    "$MODDIR/bin/pcm-bridge" -watch -watch-dir "$DATA" -watch-module "$MODDIR" -watch-sysrq="$sysrq" </dev/null >/dev/null 2>>"$DATA/watch.log" &
    echo "$!" >"$DATA/watch.pid"
    wait "$!"
    rm -f "$DATA/watch.pid"
    [ -f "$MODDIR/remove" ] && break
    sleep "$POLL"
  done
}

main() {
  mkdir -p "$DATA"
  # From the last boot: the watcher must not follow an old pid.
  rm -f "$DATA/pcm-bridge.pid" "$DATA/pcm-bridge.exit" "$DATA/watch.pid"
  note "service starting, $(grep '^version=' "$MODDIR/module.prop")"
  wait_boot
  load_kmod
  run_watcher &
  run_bridge
}

# module/test.sh sets this to load the functions without starting anything.
[ "${PCM_BRIDGE_SERVICE_TEST:-}" = 1 ] || main
