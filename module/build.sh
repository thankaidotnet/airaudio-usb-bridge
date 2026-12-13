#!/bin/sh
# Builds the Magisk module zip at module/out/airaudio-usb-bridge-<version>.zip.
# The version comes from bridge/VERSION, the one place it is kept.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
repo=$(dirname "$here")
version=$(cat "$repo/bridge/VERSION")
case $version in
[0-9]*.[0-9]*.[0-9]*) ;;
*)
  echo "bridge/VERSION must read MAJOR.MINOR.PATCH, not '$version'" >&2
  exit 1
  ;;
esac
major=${version%%.*}
rest=${version#*.}
code=$((major * 10000 + ${rest%%.*} * 100 + ${rest#*.}))

"$repo/bridge/build.sh"
# The phone player for "Play on this phone" needs a JDK and the Android SDK.
# Without them the module is built without it, and the option shows as not
# available on the phone.
monitor=$here/out/monitor
rm -rf "$monitor"
set +e
why=$("$repo/bridge/monitor/build.sh" "$monitor" 2>&1 >/dev/null)
built=$?
set -e
case $built in
0) ;;
3) echo "no Java compiler or Android SDK found: building the module without the phone player" ;;
*)
  echo "$why" >&2
  exit "$built"
  ;;
esac

stage=$here/out/stage
android=$stage/META-INF/com/google/android
rm -rf "$stage"
mkdir -p "$stage/bin" "$android"
cp "$repo/bridge/out/pcm-bridge-arm64" "$stage/bin/pcm-bridge"
if [ -f "$monitor/pcm-monitor.jar" ]; then
  cp "$monitor/pcm-monitor.jar" "$stage/bin/pcm-monitor.jar"
fi
cp "$here/customize.sh" "$here/service.sh" "$here/uninstall.sh" "$stage/"
# The licence, its notice and the disclaimer travel with the zip.
cp "$repo/LICENSE" "$repo/NOTICE" "$repo/DISCLAIMER.md" "$stage/"
cp "$here/META-INF/com/google/android/update-binary" "$here/META-INF/com/google/android/updater-script" "$android/"
sed -e "s/@VERSION@/$version/" -e "s/@VERSION_CODE@/$code/" "$here/module.prop" >"$stage/module.prop"

# The console speaker module loads only on the kernel it was built for, so
# it goes under that kernel's exact release, read from the module itself.
ko=$repo/kmod/out/usb_f_uac1spk.ko
if [ -f "$ko" ]; then
  release=$(LC_ALL=C grep -a -o 'vermagic=[^ ]*' "$ko" | head -n 1 | cut -d= -f2)
  if [ -z "$release" ]; then
    echo "no vermagic in $ko" >&2
    exit 1
  fi
  mkdir -p "$stage/kmod/$release"
  cp "$ko" "$stage/kmod/$release/"
  # The kernel module is GPL-2.0: its licence and its source go with it.
  mkdir -p "$stage/kmod/source"
  cp "$repo/kmod/COPYING" "$stage/kmod/"
  cp "$repo/kmod/uac1_speaker/Kbuild" "$repo/kmod/uac1_speaker/f_uac1spk.c" "$repo/kmod/uac1_speaker/u_audio.h" "$stage/kmod/source/"
  cp "$repo/kmod/README.md" "$stage/kmod/source/README.md"
fi

# Reproducible: fixed modes and times, sorted entries, no extra attributes.
find "$stage" -type d -exec chmod 755 {} +
find "$stage" -type f -exec chmod 644 {} +
chmod 755 "$stage/bin/pcm-bridge" "$stage"/*.sh "$android/update-binary"
find "$stage" -exec env TZ=UTC touch -t 200001010000 {} +
zip=$here/out/airaudio-usb-bridge-$version.zip
rm -f "$zip"
(cd "$stage" && find . -type f | sed 's|^\./||' | LC_ALL=C sort | TZ=UTC zip -X -D -q -9 "$zip" -@)
echo "$zip"
