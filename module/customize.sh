# Sourced by Magisk's installer, which provides ui_print, abort and set_perm.

if [ "$ARCH" != arm64 ]; then
  abort "! This phone is $ARCH. The AirAudio USB bridge needs a 64-bit ARM phone (arm64)."
fi
if [ "${MAGISK_VER_CODE:-0}" -lt 20400 ]; then
  abort "! The AirAudio USB bridge needs Magisk 20.4 or newer."
fi

set_perm "$MODPATH/bin/pcm-bridge" 0 0 0755
[ -f "$MODPATH/bin/pcm-monitor.jar" ] && set_perm "$MODPATH/bin/pcm-monitor.jar" 0 0 0644
set_perm "$MODPATH/service.sh" 0 0 0755
set_perm "$MODPATH/uninstall.sh" 0 0 0755

# A new install is a new try for the console speaker module (see service.sh).
rm -f /data/adb/pcm-bridge/kmod-loading

# The check tells what the phone can do now. If this zip carries the console
# speaker part for this kernel and it is not loaded yet, that changes at the
# next boot, so the verdict is labelled as today's.
pending=false
if [ -f "$MODPATH/kmod/$(uname -r)/usb_f_uac1spk.ko" ] && [ ! -d /sys/module/usb_f_uac1spk ]; then
  pending=true
fi
ui_print "- What this phone can do now:"
if [ "$BOOTMODE" = true ]; then
  "$MODPATH/bin/pcm-bridge" -check 2>&1 | while IFS= read -r line; do
    if $pending; then
      case $line in
      "Verdict: "*) line="Verdict until the next boot: ${line#Verdict: }" ;;
      esac
    fi
    ui_print "  $line"
  done
else
  ui_print "  Install from the Magisk app to see this check."
fi
if $pending; then
  ui_print "- This zip has the console speaker part for this phone's kernel."
  ui_print "  It loads at the next boot. A PlayStation 5 accepted it: it lists"
  ui_print "  the phone as \"USB Headphones (M2101K6G)\"."
fi
if [ -f "$MODPATH/bin/pcm-monitor.jar" ]; then
  ui_print "- Play on this phone (on the status page) can also play the"
  ui_print "  sound on this phone's speaker or headphones, for checks."
fi
ui_print "- Reboot. Then open http://127.0.0.1:47000/ in a browser on this phone."
