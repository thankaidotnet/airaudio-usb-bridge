#!/bin/sh
# Builds one out-of-tree kernel module on the phone and pulls the .ko back.
# Runs on the Mac. Needs the Ubuntu tree from phone_chroot.sh with the kernel
# source prepared in /build/kernel (see kmod/README.md).
#
#   tools/build_kmod.sh kmod/uac1_speaker
#
# The module is built against Module.symvers recovered from the phone's own
# boot image by kcrc_extract.py, so the kernel accepts its symbol versions.
set -eu

dir=${1:?usage: build_kmod.sh <module dir>}
name=$(basename "$dir")
cd "$(dirname "$0")/.."

adb shell "su -c 'rm -rf /data/local/ubuntu/build/kmod/$name /data/local/tmp/kmod-$name; mkdir -p /data/local/ubuntu/build/kmod'"
adb push "$dir" "/data/local/tmp/kmod-$name" > /dev/null
adb shell "su -c 'cp -r /data/local/tmp/kmod-$name /data/local/ubuntu/build/kmod/$name && rm -rf /data/local/tmp/kmod-$name'"

adb shell "su -c 'sh /data/local/tmp/phone_chroot.sh run \"cd /build/kernel && make O=out ARCH=arm64 LLVM=1 CROSS_COMPILE_ARM32=arm-linux-gnueabi- M=/build/kmod/$name modules 2>&1 | tail -40 && modinfo /build/kmod/$name/*.ko\"'"

mkdir -p kmod/out
for ko in $(adb shell "su -c 'ls /data/local/ubuntu/build/kmod/$name/*.ko'" | tr -d '\r'); do
  adb shell "su -c 'cp $ko /data/local/tmp/ && chmod 644 /data/local/tmp/$(basename "$ko")'"
  adb pull "/data/local/tmp/$(basename "$ko")" kmod/out/ > /dev/null
  shasum -a 256 "kmod/out/$(basename "$ko")"
done
