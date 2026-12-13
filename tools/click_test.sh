#!/bin/sh
# Input-path test with the Mac as the audio source. Runs on the Mac.
#
#   tools/click_test.sh [seconds] [part of the phone's line in ffmpeg's device list]
#
# Plays clicks into the phone's USB sound card, then reports how long each
# click took from its arrival over USB to an HTTP client on the phone, and
# whether any audio frame was lost. All timing comes from the phone's own
# clock. No sound leaves the phone: nothing is sent to a speaker.
#
# Needs: the gadget up with adb (tools/gadget_audio.sh up uac1spk), and
# pcm-bridge and tap in /data/local/tmp on the phone.
set -eu

seconds=${1:-120}
name=${2:-}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

card=$(adb shell 'su -c "grep -E UAC[12]Gadget /proc/asound/cards"' | head -1)
[ -n "$card" ] || { echo "the phone has no USB gadget sound card. Run gadget_audio.sh up first"; exit 1; }
echo "phone card: $card"

# ffmpeg numbers the Mac's audio devices, as "index name, id". It often
# prints the name as (null), so pick the phone by the id of a USB sound card,
# which holds maker and model.
ffmpeg -hide_banner -f lavfi -i "anullsrc=r=48000:cl=stereo" -t 0.05 \
  -f audiotoolbox -list_devices true - 2>&1 |
  sed -n -E 's/^.*\] \[([0-9]+)\] +(.*)$/\1 \2/p' > "$work/devices"
if [ -n "$name" ]; then
  index=$(grep -i -F "$name" "$work/devices" | head -1 | cut -d' ' -f1)
else
  # the one USB sound card, if there is exactly one
  if [ "$(grep -c 'AppleUSBAudioEngine:' "$work/devices")" = 1 ]; then
    index=$(grep 'AppleUSBAudioEngine:' "$work/devices" | cut -d' ' -f1)
  fi
fi
if [ -z "$index" ]; then
  echo "cannot tell which Mac audio output is the phone. Pass part of its line as the second argument:"
  cat "$work/devices"
  exit 1
fi
# Maker and model only: the rest of the id is the phone's serial number.
echo "mac output: $(grep -E "^$index " "$work/devices" | cut -d: -f1-3)"

adb shell 'su -c "pkill -x tap; pkill -x pcm-bridge; cd /data/local/tmp &&
  (setsid ./pcm-bridge -source alsa -listen 127.0.0.1:47000 -trace -trace-threshold 8192 >pcm-bridge.log 2>&1 </dev/null &)"'
until adb shell 'su -c "grep -q listening /data/local/tmp/pcm-bridge.log"'; do sleep 0.5; done
adb shell 'su -c "cd /data/local/tmp && (setsid ./tap >tap.log 2>&1 </dev/null &)"'

echo "playing $seconds s of clicks"
/usr/bin/python3 -I "$here/clicks.py" generate "$seconds" |
  ffmpeg -hide_banner -loglevel error -f s16le -ar 48000 -ac 2 -i - \
    -c:a pcm_s16le -f audiotoolbox -audio_device_index "$index" -

# Wait for the daemon's next counters line (it logs one every 10 s), so the
# counters in the report cover the whole run.
counters() { adb shell 'su -c "grep -c frames_dropped /data/local/tmp/pcm-bridge.log"' | tr -d '\r'; }
before=$(counters)
until [ "$(counters)" -gt "$before" ]; do sleep 1; done
adb exec-out 'su -c "cat /data/local/tmp/pcm-bridge.log"' > "$work/bridge.log"
adb exec-out 'su -c "cat /data/local/tmp/tap.log"' > "$work/tap.log"
/usr/bin/python3 -I "$here/clicks.py" report "$work/bridge.log" "$work/tap.log" "$seconds"
