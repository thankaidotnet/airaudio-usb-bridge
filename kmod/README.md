# Kernel modules

The phone's kernel has the USB audio core built in, but not the USB Audio Class 1 function a PlayStation needs. These modules add it without replacing the kernel.

- `uac1_speaker/` builds `usb_f_uac1spk.ko`: a plain stereo speaker, 48 kHz 16-bit, shaped like a device known to work on a PS5. Its gadget function name is `uac1spk`. This is the one in use.
- `uac1/` is the kernel tree's own Class 1 function, unchanged, kept for comparison. It is a headset shape with a microphone and a sidetone mixer.
- `reference/` holds the parts of the kernel tree the module is written against. Nothing there is built.

## Build it for your phone

You need this module only for a console: a PlayStation 5 did not accept the computer speaker when tested. For a Mac, the computer speaker (USB Audio Class 2) is enough: on the phone in the worked example, a Mac accepted it in a short test by hand. A PC or an iPad should accept it too, but that is not tested. Phones that launched with Android 12 or later run Google's generic kernel, whose configuration builds the computer speaker in (read from the configurations, not tried on such a phone); phones updated to Android 12 keep their older kernel, and those vary. The module has been built and tested for one kernel only, the one in the worked example below, so for any other phone this is new ground. Expect some work, and some phones will not take it at all.

### 1. Can your phone take the module?

In a root shell on the phone:

```sh
uname -r                                     # the exact kernel version, for example 4.14.284-VantomKernel
cat /proc/version                            # which compiler built the kernel
ls /config/usb_gadget/                       # USB settings in configfs: one or more folders such as g1
grep -c -E '[[:space:]](g_audio_setup|u_audio_start_capture)([[:space:]]|$)' /proc/kallsyms
cat /sys/module/module/parameters/sig_enforce 2>/dev/null
```

- The `grep` must print `2` (the phone in the example does). The module is built on the kernel's own USB audio core (`u_audio`), which comes with the computer speaker. If it prints `0`, the core is missing or not loaded, and this module cannot load as it is.
- If `sig_enforce` prints `Y`, the kernel refuses every module not signed with its maker's key. Then only a kernel built without that rule, such as a custom kernel, can take it.
- The kernel's own Class 1 function (`uac1`), where a kernel has it, is a headset with a microphone. The bridge does not use it.

### 2. Get the exact kernel source

You need the source of the kernel that runs on the phone, at the exact version. For a custom ROM or kernel, look in its developer's repository; for a phone maker's own firmware, look on the maker's open source site (the GPL obliges them to publish it); for a phone with Google's generic kernel, use the Android common kernel branch that matches `uname -r`. If the source is not quite the right one, step 4 tells you.

### 3. Set up the build

In the kernel source folder. Build on a Linux computer, or on the phone itself in an Ubuntu userland as in the worked example. Use the compiler family that `/proc/version` names (clang or GCC), at a close version.

```sh
make O=out ARCH=arm64 <your phone's defconfig>
make O=out ARCH=arm64 modules_prepare
```

Add `LLVM=1` for a kernel built with clang, or `CROSS_COMPILE=aarch64-linux-gnu-` for GCC on a computer.

### 4. Match the version string and the checksums

The kernel accepts a module only if both of these match it exactly:

- **The version string.** `modinfo` of the built module must show the same `vermagic` as a module that came with the phone, for example `modinfo /vendor/lib/modules/<any>.ko` on the phone. It includes the version suffix (`CONFIG_LOCALVERSION`) and flags such as `SMP preempt mod_unload modversions aarch64`.
- **A checksum for every kernel function the module uses** (about 20). Take the phone's own checksums: from the maker's `Module.symvers` if it is published, or from the phone's boot image with `tools/kcrc_extract.py boot.img Module.symvers`. Put that file at `out/Module.symvers`. `kcrc_extract.py` was written for arm64 kernels 4.14; newer kernels store the checksums differently, so it may need changes there.

If the checksums still differ after a build, the configuration differs from the one the phone's kernel was built with. Change options until they match. On the phone in the example, one option made the difference (`CONFIG_RT_GROUP_SCHED`). Do not trust `/proc/config.gz`: on that phone it was not the real configuration.

### 5. Use your kernel's audio header

`uac1_speaker/u_audio.h` is a copy from kernel 4.14. Replace it with your kernel's own `drivers/usb/gadget/function/u_audio.h`. If the structures `uac_params` or `g_audio` differ, `f_uac1spk.c` needs changes to match. Newer kernels changed this part (they added volume and mute controls, for example), so on kernel 5.x expect to port the module.

### 6. Build

Still in the kernel source folder:

```sh
make O=out ARCH=arm64 M=/path/to/kmod/uac1_speaker modules
modinfo /path/to/kmod/uac1_speaker/usb_f_uac1spk.ko
```

### 7. Test it by hand, near the phone

Keep a second way into the phone, adb over Wi-Fi, before you start. During development a USB change once made adb stop answering until the phone was restarted.

```sh
insmod /data/local/tmp/usb_f_uac1spk.ko; dmesg | tail -5
mkdir /config/usb_gadget/g1/functions/uac1spk.test && ls /config/usb_gadget/g1/functions/uac1spk.test
rmdir /config/usb_gadget/g1/functions/uac1spk.test
```

- "disagrees about version of symbol" in `dmesg`: the checksums differ (step 4).
- "Exec format error", or a complaint about the version: the version string differs (step 4).
- The folder lists `c_chmask c_srate c_ssize req_number`: the module works. A restart unloads it.

### 8. Let the bridge use it

Copy the module into the installed Magisk module, under a folder named exactly like `uname -r`, and restart the phone:

```sh
dir=/data/adb/modules/airaudio_usb_bridge/kmod/$(uname -r)
mkdir -p "$dir" && cp /data/local/tmp/usb_f_uac1spk.ko "$dir/"
```

The status page then offers the console speaker, and "Automatic" uses it. Installing a new version of the Magisk module replaces that folder, so copy your module in again after each update. If it works for you, share it in an issue with your phone model and the output of `uname -r`, so that it can ship in the zip for everyone on that kernel.

## Worked example: Redmi Note 10 Pro (sweet)

### What the module must match

The kernel checks a module in two ways before loading it: the version string, and a checksum (CRC) for every kernel symbol the module uses. Both have to match the running kernel exactly.

- Source: `vantoman/kernel_xiaomi_sm6150` at commit `26a02090ec17dcdafd80f9c1e8e747e00ff24ff4`.
- Config: `sweet_defconfig` with `CONFIG_RT_GROUP_SCHED` turned off. The published defconfig has it on, the kernel on the phone was built with it off. Found by comparing symbol CRCs; with it off, all 322 symbols compared across the gadget stack, the module loader, the device core and the ALSA core match.
- Symbol CRCs: read from the phone's own boot image by `tools/kcrc_extract.py`. No full kernel build is needed.
- `/proc/config.gz` on the phone is not the real config. Do not use it.

### Build

The build runs on the phone, in an Ubuntu 22.04 userland under `/data/local/ubuntu`, because the Mac has neither the disk space nor a Linux toolchain. One-time setup, from the repo root on the Mac:

```sh
adb push tools/phone_chroot.sh /data/local/tmp/
adb push ubuntu-base-22.04.5-base-arm64.tar.gz /data/local/tmp/
adb shell su -c 'sh /data/local/tmp/phone_chroot.sh setup /data/local/tmp/ubuntu-base-22.04.5-base-arm64.tar.gz'
adb shell su -c 'sh /data/local/tmp/phone_chroot.sh run "apt-get update && apt-get install -y --no-install-recommends clang-15 lld-15 llvm-15 gcc libc6-dev make bc bison flex libssl-dev libelf-dev perl python3 curl ca-certificates xz-utils cpio kmod gcc-arm-linux-gnueabi"'
```

Then, inside `phone_chroot.sh run`:

```sh
mkdir -p /build && cd /build
curl -fsSL -o k.tgz https://github.com/vantoman/kernel_xiaomi_sm6150/archive/26a02090ec17dcdafd80f9c1e8e747e00ff24ff4.tar.gz
tar xzf k.tgz && rm k.tgz && mv kernel_xiaomi_sm6150-26a02090* kernel && cd kernel
M="make O=out ARCH=arm64 LLVM=1 CROSS_COMPILE_ARM32=arm-linux-gnueabi- -j8"
$M sweet_defconfig
./scripts/config --file out/.config --disable RT_GROUP_SCHED
$M olddefconfig && $M modules_prepare
```

Copy the recovered `Module.symvers` to `/build/kernel/out/Module.symvers`:

```sh
python3 tools/kcrc_extract.py boot.img Module.symvers     # boot.img dumped from the phone
```

After that, each build is one command on the Mac. It prints the module's version string, which must read `4.14.284-VantomKernel SMP preempt mod_unload modversions aarch64`.

```sh
tools/build_kmod.sh kmod/uac1_speaker      # result: kmod/out/usb_f_uac1spk.ko
```

### Load and use

```sh
adb push kmod/out/usb_f_uac1spk.ko /data/local/tmp/
adb shell su -c 'insmod /data/local/tmp/usb_f_uac1spk.ko'
adb shell su -c 'sh /data/local/tmp/gadget_audio.sh up uac1spk'
```

The module is not loaded at boot yet. A reboot returns the phone to plain adb.

### Test without a console

Both scripts run on the Mac.

```sh
/usr/bin/python3 -I tools/uac1_host_check.py   # descriptors against the known-good PS5 speaker, then the class requests
tools/click_test.sh 120                        # lost frames and input latency, Mac as the audio source
```

Test the audio-only shape, since that is what a console sees. It has no adb over USB, so set up adb over Wi-Fi first and point the scripts at it:

```sh
adb tcpip 5555 && adb connect <phone address>:5555
adb -s <phone address>:5555 shell su -c 'setsid sh /data/local/tmp/gadget_audio.sh up uac1spk noadb >/data/local/tmp/gadget_audio.log 2>&1 </dev/null &'
ANDROID_SERIAL=<phone address>:5555 tools/click_test.sh 120
```

macOS asks "Allow accessory to connect?" the first time it sees a new shape of the phone. Nothing works until that is allowed.

## Known limits

- Next to adb, sampling-rate requests go to adb, not to the speaker. The kernel offers every endpoint request to FunctionFS first, and FunctionFS matches by endpoint number without the direction. adb's IN endpoint 1 therefore takes the requests for the audio OUT endpoint 1, and adbd acknowledges them with no data. Sound still works. The audio-only shape is not affected.
- The port cannot be forced to full speed. `echo full > /sys/devices/platform/soc/a600000.ssusb/speed` sends the USB controller into an error loop and the phone leaves the bus. `echo high` to the same file brings it back. The module's full-speed descriptors are right (a host can read them), but the phone always connects at high speed.
- One instance only. A second `uac1spk` function fails to bind with `EBUSY`.
- Volume and mute from the host are stored and can be read back. They are not applied to the samples.
