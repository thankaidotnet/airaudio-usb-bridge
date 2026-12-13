#!/bin/sh
# Bit-for-bit check of the USB audio path, with or without processor load on
# the phone. Runs on the Mac. The phone must be a USB speaker of this Mac and
# reachable over adb, and no other client may be reading /v1/pcm (AirAudio
# stopped): the bridge serves one reader.
#
#   ANDROID_SERIAL=<phone> tools/usb_stress_check.sh LABEL           eight busy loops on the phone for 22 s
#   ANDROID_SERIAL=<phone> tools/usb_stress_check.sh LABEL nostress  the same run with the phone idle
#
# It plays ten seconds of quiet seeded noise into the phone's USB speaker,
# reads it back from the bridge and reports how much audio is missing and how
# much silence the bridge put in. Losses on the way into the phone do not show
# in the bridge's own counters, which is why this compares the samples.
#
# Needs ffmpeg with the audiotoolbox output, swift (for the volume helper next
# to this script) and python3. It sets the Mac's volume for the phone's
# speaker to 1.0 for the run and puts the old value back. The noise is quiet
# (peak 600 of 32768), but keep AirAudio stopped anyway.
set -eu
: "${ANDROID_SERIAL:?set ANDROID_SERIAL to the phone}"
LABEL=${1:?usage: usb_stress_check.sh LABEL [nostress]}
MODE=${2:-stress}
HERE=$(cd "$(dirname "$0")" && pwd)
ADB=${ADB:-$HOME/Library/Android/sdk/platform-tools/adb}
FFMPEG=${FFMPEG:-ffmpeg}
WORK=${WORK:-${TMPDIR:-/tmp}/usb_stress_check}
mkdir -p "$WORK"
cd "$WORK"

if [ ! -f noise.raw ]; then
  python3 - <<'PY'
import random, struct
r = random.Random(20261211)
body = b''.join(struct.pack('<hh', r.randint(-600, 600), r.randint(-600, 600)) for _ in range(48000 * 10))
open('body.raw', 'wb').write(body)
open('noise.raw', 'wb').write(b'\0' * (4 * 72000) + body + b'\0' * (4 * 72000))
PY
fi

# The phone's speaker among ffmpeg's output devices: the one USB audio
# device, or the one whose line contains $PHONE_AUDIO (part of its name).
USBDEV=$("$FFMPEG" -hide_banner -f lavfi -i anullsrc -t 0.05 -f audiotoolbox -list_devices true - 2>&1 |
  grep 'AppleUSBAudioEngine:' | grep -i -F -- "${PHONE_AUDIO:-AppleUSBAudioEngine:}")
case $(printf '%s\n' "$USBDEV" | grep -c .) in
1) INDEX=$(printf '%s\n' "$USBDEV" | sed -n 's/.*\] \[\([0-9]*\)\].*/\1/p') ;;
0) echo "the Mac lists no USB audio device${PHONE_AUDIO:+ matching PHONE_AUDIO=$PHONE_AUDIO}"; exit 1 ;;
*) echo "several USB audio devices; set PHONE_AUDIO to part of the phone's name"; exit 1 ;;
esac

OLD=$(swift "$HERE/mac_usb_volume.swift" | sed -n 's/^element 0: volume \([0-9.]*\).*/\1/p')
[ -n "$OLD" ] || { echo "could not read the Mac's volume for the phone's speaker"; exit 1; }
restore() { swift "$HERE/mac_usb_volume.swift" "$OLD" >/dev/null 2>&1 || true; }
trap restore EXIT
swift "$HERE/mac_usb_volume.swift" 1.0 >/dev/null

"$ADB" forward tcp:47000 tcp:47000 >/dev/null
counters() {
  curl -s --max-time 3 http://127.0.0.1:47000/v1/status | python3 -c '
import json, sys
c = json.load(sys.stdin)["counters"]
print(sys.argv[1], "dropped", c["frames_dropped"], "overruns", c["overruns"], "socket", c["socket_frames_dropped"])' "$1"
}

curl -s --max-time 30 "http://127.0.0.1:47000/v1/pcm?rate=48000" -o "cap-$LABEL.wav" &
sleep 2
counters before
if [ "$MODE" != nostress ]; then
  # Detached, so the adb call returns; each loop ends by itself.
  perl -e 'alarm 8; exec @ARGV' "$ADB" shell 'su -c "for i in 1 2 3 4 5 6 7 8; do setsid timeout 22 sh -c \"while :; do :; done\" >/dev/null 2>&1 </dev/null & done"' || true
fi
"$FFMPEG" -hide_banner -loglevel error -re -f s16le -ar 48000 -ac 2 -i noise.raw -f audiotoolbox -audio_device_index "$INDEX" - </dev/null
counters after
wait

python3 - "cap-$LABEL.wav" <<'PY'
import sys
pcm = open(sys.argv[1], 'rb').read()[44:]
body = open('body.raw', 'rb').read()
F = 4
start = pcm.find(body[:4000])
if start < 0:
    sys.exit('the start of the noise is not in the capture: damaged in its first 20 ms, or nothing arrived')
pos_c, pos_b, same, lost, added = start, 0, 0, [], []
while pos_b < len(body) - 4000 and pos_c < len(pcm) - 4000:
    n = 0
    while pos_b + n + 4096 <= len(body) and pcm[pos_c+n:pos_c+n+4096] == body[pos_b+n:pos_b+n+4096]:
        n += 4096
    while pos_b + n + F <= len(body) and pcm[pos_c+n:pos_c+n+F] == body[pos_b+n:pos_b+n+F]:
        n += F
    same += n; pos_c += n; pos_b += n
    if pos_b >= len(body) - 4000:
        break
    for skip in range(0, 96001, 48):  # noise frames missing from the capture, in 1 ms steps
        j = pcm.find(body[pos_b + skip*F: pos_b + skip*F + 256], pos_c, pos_c + 48000*F)
        if j >= 0 and (j - pos_c) % F == 0:
            break
    else:
        print('could not line the capture up again %.3f s into the noise' % (pos_b / 192000))
        break
    extra = (j - pos_c) // F
    if skip:
        lost.append(skip)
    if extra:
        added.append((extra, pcm[pos_c:j].count(b'\0') == j - pos_c))
    pos_b += skip * F; pos_c = j
print('identical %.2f%% of the 10 s; lost: %d events, %.1f ms; put in: %d events, %.1f ms (%s)' % (
    100 * same / len(body), len(lost), sum(lost) / 48, len(added), sum(a[0] for a in added) / 48,
    'all silence' if all(a[1] for a in added) else 'not all silence'))
PY
