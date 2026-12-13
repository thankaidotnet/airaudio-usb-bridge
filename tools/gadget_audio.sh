#!/system/bin/sh
# Turns the phone into a USB sound card. Runs on the phone as root.
# Nothing here survives a reboot.
# pcm-bridge -gadget does the same steps at boot (see bridge/README.md).
#
#   gadget_audio.sh up uac1spk         PS5-shaped Class 1 speaker, next to adb
#   gadget_audio.sh up uac1spk noadb   the speaker alone, as a console sees it
#   gadget_audio.sh up uac2            built-in Class 2 card, next to adb
#   gadget_audio.sh down               back to plain adb
#   gadget_audio.sh status
#
# uac1spk needs the module first: insmod usb_f_uac1spk.ko
#
# Re-enumerating drops the adb session that started this script, so start it
# detached:
#   adb shell su -c 'setsid sh /data/local/tmp/gadget_audio.sh up uac1spk \
#       >/data/local/tmp/gadget_audio.log 2>&1 </dev/null &'
# With noadb there is no adb over USB afterwards. Reach the phone over Wi-Fi
# adb, or reboot it to get plain adb back.

G=/config/usb_gadget/g1
C=$G/configs/b.1
RATE=${RATE:-48000}
# USB requests kept queued per audio endpoint. The Class 2 driver's default
# of 2 loses whole 1 ms packets whenever its completion interrupt runs more
# than about 2 ms late: measured at one to two gaps of 3 to 4 ms per 30 s.
# With 16 there were none in two minutes.
REQS=${REQS:-16}
UDC_NAME=$(getprop sys.usb.controller)

say() { echo "$(date +%H:%M:%S) $*"; }

unbind() {
  [ -n "$(cat $G/UDC)" ] || return 0
  echo none > $G/UDC
}

bind() {
  echo "$UDC_NAME" > $G/UDC
}

wait_state() {
  # Up to 20 s for the host to configure the device.
  i=0
  while [ $i -lt 40 ]; do
    s=$(cat /sys/class/udc/$UDC_NAME/state 2>/dev/null)
    [ "$s" = "configured" ] && { say "udc state: configured"; return 0; }
    i=$((i + 1))
    sleep 0.5
  done
  say "udc state after 20 s: $s (host has not configured the device)"
  return 1
}

status() {
  say "UDC=$(cat $G/UDC) state=$(cat /sys/class/udc/$UDC_NAME/state) speed=$(cat /sys/class/udc/$UDC_NAME/current_speed)"
  say "id=$(cat $G/idVendor):$(cat $G/idProduct) class=$(cat $G/bDeviceClass)/$(cat $G/bDeviceSubClass)/$(cat $G/bDeviceProtocol)"
  for l in $C/f*; do [ -L "$l" ] && say "config link ${l##*/} -> $(readlink $l | sed 's|.*/||')"; done
  for f in $G/functions/uac2.pcm $G/functions/uac1spk.pcm; do
    [ -d $f ] && say "${f##*/}: c_chmask=$(cat $f/c_chmask) c_srate=$(cat $f/c_srate) c_ssize=$(cat $f/c_ssize) req_number=$(cat $f/req_number)"
  done
  cat /proc/asound/cards
}

clear_links() {
  for l in $C/f*; do [ -L "$l" ] && rm "$l"; done
  for f in $G/functions/uac2.pcm $G/functions/uac1spk.pcm; do
    [ -d $f ] && rmdir $f
  done
}

up() {
  func=$1
  adb=${2:-adb}
  [ -n "$UDC_NAME" ] || { say "no sys.usb.controller"; exit 1; }
  case "$func" in uac2|uac1spk) ;; *) say "unknown function $func"; exit 2 ;; esac
  F=$G/functions/$func.pcm
  say "unbinding $UDC_NAME"
  unbind
  clear_links
  if ! mkdir $F; then
    say "kernel has no $func function (for uac1spk, insmod the module first)"
    ln -s $G/functions/ffs.adb $C/f1
    bind
    exit 1
  fi
  echo 3 > $F/c_chmask
  echo "$RATE" > $F/c_srate
  echo 2 > $F/c_ssize
  echo "$REQS" > $F/req_number
  if [ "$func" = uac2 ]; then
    # The 4.14 Class 2 driver always exposes a phone-to-host stream too.
    echo 3 > $F/p_chmask
    echo "$RATE" > $F/p_srate
    echo 2 > $F/p_ssize
    # Its interface association has to be announced in the device class.
    echo 0xEF > $G/bDeviceClass
    echo 0x02 > $G/bDeviceSubClass
    echo 0x01 > $G/bDeviceProtocol
  else
    echo 0x00 > $G/bDeviceClass
    echo 0x00 > $G/bDeviceSubClass
    echo 0x00 > $G/bDeviceProtocol
  fi
  # Linux Foundation ids. A different product id per shape, so a host does
  # not reuse what it cached for another one.
  echo 0x1d6b > $G/idVendor
  if [ "$adb" = noadb ]; then
    ln -s $F $C/f1
    echo 0x0101 > $G/idProduct
    echo "$func" > $C/strings/0x409/configuration
  else
    # Audio first: its interface numbers then match an audio-only device.
    # Next to adb, the host's sampling-rate requests land in adbd instead of
    # the audio function (FunctionFS claims endpoint requests by number).
    # Sound works, but test what a console sees with noadb.
    ln -s $F $C/f1
    ln -s $G/functions/ffs.adb $C/f2
    [ "$func" = uac2 ] && echo 0x0104 > $G/idProduct || echo 0x0105 > $G/idProduct
    echo "$func+adb" > $C/strings/0x409/configuration
  fi
  say "binding $UDC_NAME"
  bind
  wait_state
  status
}

down() {
  say "unbinding $UDC_NAME"
  unbind
  clear_links
  ln -s $G/functions/ffs.adb $C/f1
  echo 0x18d1 > $G/idVendor
  echo 0x4ee7 > $G/idProduct
  echo 0x00 > $G/bDeviceClass
  echo 0x00 > $G/bDeviceSubClass
  echo 0x00 > $G/bDeviceProtocol
  echo "adb" > $C/strings/0x409/configuration
  say "binding $UDC_NAME"
  bind
  wait_state
  status
}

case "${1:-status}" in
  up) up "${2:-}" "${3:-}" ;;
  down) down ;;
  status) status ;;
  *) echo "usage: $0 up <uac2|uac1spk> [noadb] | down | status"; exit 2 ;;
esac
