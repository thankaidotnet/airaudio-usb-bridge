#!/bin/sh
# Builds the phone player, OUT/pcm-monitor.jar (default OUT: bridge/monitor/out).
# Needs a JDK (JAVA_HOME, else Android Studio's bundled one, else javac on the
# PATH) and an Android SDK (ANDROID_HOME, ANDROID_SDK_ROOT or
# ~/Library/Android/sdk) with a platform and build tools; the newest of each
# is used. Without them it prints one line and exits with status 3. The jar
# is the same bit for bit from the same sources and tools.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
out=${1:-$here/out}

studio="/Applications/Android Studio.app/Contents/jbr/Contents/Home"
jdk=
for home in "${JAVA_HOME:-}" "$studio"; do
  if [ -n "$home" ] && [ -x "$home/bin/javac" ]; then
    jdk=$home
    break
  fi
done
if [ -z "$jdk" ] && command -v javac >/dev/null 2>&1; then
  jdk=$(cd "$(dirname "$(command -v javac)")/.." && pwd)
fi
sdk=
for dir in "${ANDROID_HOME:-}" "${ANDROID_SDK_ROOT:-}" "$HOME/Library/Android/sdk"; do
  if [ -n "$dir" ] && [ -d "$dir/platforms" ] && [ -d "$dir/build-tools" ]; then
    sdk=$dir
    break
  fi
done
newest() { # the last of the paths given, by version
  for p in "$@"; do [ -e "$p" ] && echo "$p"; done | sort -V | tail -n 1
}
platform=
d8=
if [ -n "$sdk" ]; then
  platform=$(newest "$sdk"/platforms/android-*/android.jar)
  d8=$(newest "$sdk"/build-tools/*/d8)
fi
if [ -z "$jdk" ] || [ -z "$platform" ] || [ -z "$d8" ]; then
  echo "no Java compiler or Android SDK found (JAVA_HOME, ANDROID_HOME): the phone player is not built" >&2
  exit 3
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/classes" "$work/dex" "$out"
"$jdk/bin/javac" -source 11 -target 11 -encoding UTF-8 -Xlint:-options -nowarn \
  -classpath "$platform" -d "$work/classes" "$here/Level.java" "$here/Monitor.java"
# d8 is a script that runs Java itself.
JAVA_HOME=$jdk "$d8" --release --min-api 26 --lib "$platform" --output "$work/dex" "$work"/classes/*.class
# Reproducible: one entry, fixed time and mode, no extra attributes.
chmod 644 "$work/dex/classes.dex"
TZ=UTC touch -t 200001010000 "$work/dex/classes.dex"
rm -f "$out/pcm-monitor.jar"
(cd "$work/dex" && TZ=UTC zip -X -D -q -9 "$out/pcm-monitor.jar" classes.dex)
echo "$out/pcm-monitor.jar"
