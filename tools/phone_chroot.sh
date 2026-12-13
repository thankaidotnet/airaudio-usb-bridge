#!/system/bin/sh
# An Ubuntu userland on the phone, used to build kernel modules natively.
# Runs on the phone as root. The Mac is short on disk; the phone is not.
#
#   phone_chroot.sh setup /data/local/tmp/ubuntu-base-22.04.5-base-arm64.tar.gz
#   phone_chroot.sh run 'apt-get update'
#   phone_chroot.sh umount
#   phone_chroot.sh remove        unmounts, then deletes the whole tree

R=/data/local/ubuntu
BB=/data/adb/magisk/busybox

mounted() { grep -q " $R/$1 " /proc/mounts; }

mount_all() {
  mounted proc || mount -t proc proc $R/proc
  mounted sys || mount -t sysfs sys $R/sys
  mounted dev || mount -o bind /dev $R/dev
  mounted dev/pts || mount -t devpts devpts $R/dev/pts
  mounted tmp || mount -t tmpfs -o mode=1777 tmpfs $R/tmp
}

umount_all() {
  for m in tmp dev/pts dev sys proc; do
    mounted $m && umount $R/$m
  done
  if grep -q " $R/" /proc/mounts; then
    echo "still mounted under $R:"; grep " $R/" /proc/mounts
    return 1
  fi
}

case "$1" in
  setup)
    [ -f "$2" ] || { echo "no tarball at $2"; exit 1; }
    [ -e $R/bin ] && { echo "$R already exists"; exit 1; }
    mkdir -p $R && $BB tar -xzpf "$2" -C $R || exit 1
    # Android gives network sockets only to group inet or to root, and apt
    # drops to its own user for downloads.
    echo 'APT::Sandbox::User "root";' > $R/etc/apt/apt.conf.d/01-android
    echo 'nameserver 1.1.1.1' > $R/etc/resolv.conf
    echo 'nameserver 8.8.8.8' >> $R/etc/resolv.conf
    mount_all
    ;;
  run)
    [ -e $R/bin ] || { echo "run setup first"; exit 1; }
    mount_all
    shift
    exec chroot $R /usr/bin/env -i HOME=/root TERM=xterm LANG=C.UTF-8 DEBIAN_FRONTEND=noninteractive \
      PATH=/usr/lib/llvm-15/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
      /bin/bash -c "$*"
    ;;
  umount)
    umount_all
    ;;
  remove)
    umount_all || exit 1
    rm -rf $R
    ;;
  *)
    echo "usage: $0 setup <tarball> | run <command> | umount | remove"
    exit 2
    ;;
esac
