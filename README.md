<img src="assets/icon.svg" width="64" height="64" alt="">

# AirAudio USB bridge

Turn a rooted Android phone into a USB speaker for a game console or a computer, and play that sound on HomePods and Google Cast speakers with the [AirAudio](https://play.google.com/store/apps/details?id=net.thankai.airaudiostream) app on the same phone.

```
console or computer ──USB──▶ phone (this module) ──▶ AirAudio ──Wi-Fi──▶ HomePods / Cast speakers
```

**Free for personal, hobby and experimental use. Not for commercial use:** you may not sell it, or use it in or for a paid product, a paid service or a company's work, without written permission. See [LICENSE](LICENSE).

> **Warning: use at your own risk.** This needs a rooted phone and changes how its USB port works. Rooting, unlocking a bootloader and running root software can erase your data, stop the phone from starting, void its warranty, or harm the phone or what you connect to it. The authors accept no responsibility for any damage or loss. Read [DISCLAIMER.md](DISCLAIMER.md) before you start. By using this project you accept it.

**New to rooting or Magisk?** Start with the step-by-step guide: [GETTING-STARTED.md](GETTING-STARTED.md). It includes a prompt you can give an AI assistant to help you through it.

## How it works

The phone shows up on the console or computer as a USB sound card. A small program on the phone, the bridge, takes in that sound and hands it to AirAudio over the phone's own loopback address, `http://127.0.0.1:47000`. Nothing is reachable from outside the phone. AirAudio then plays it on your speakers.

## Status

Version 0.5.8 is the first public release. It has been tested on **one phone**: a Redmi Note 10 Pro (`sweet`) with PixelOS (Android 12L), kernel `4.14.284-VantomKernel`, Magisk 31.

| Source | Result |
| --- | --- |
| PlayStation 5 | Works with the console speaker. The PS5 lists the phone as "USB Headphones (M2101K6G)". It did not accept the computer speaker. |
| Mac | Works. With the console speaker the sound arrived bit for bit, also with the phone under load. |
| PC, iPad | Expected to work, not tested. |
| Xbox | Not expected to work: Xbox consoles take no generic USB speakers. Not tested. |
| Any other phone | Not tested. See "Which phones can do what". |

With AirAudio 3.1 the bridge sends 44.1 kHz. AirAudio 3.2 can ask for 48 kHz, and then gets the sound unchanged. The whole chain, from a Mac's USB output to the sound reaching a microphone near the HomePods, measured 226 to 245 ms with AirAudio's latency offset at 150 ms. HomePods play nothing below an offset of about 75 ms; 100 ms played cleanly from a fresh start. Some static at low offsets came from Wi-Fi, not from the bridge.

Known issues in 0.5.8 are listed in [CHANGELOG.md](CHANGELOG.md).

## What you need

- An Android phone rooted with [Magisk](https://github.com/topjohnwu/Magisk) (tested with Magisk 31), with a 64-bit ARM processor.
- AirAudio installed on that phone: version 3.1 needs Android 12L or later, version 3.2 needs Android 10 or later.
- A USB cable that carries data, not only power.

## Which phones can do what

| What the phone offers | Works with | Which phones |
| --- | --- | --- |
| Console speaker (USB Audio Class 1) | PlayStation 5 and Mac: tested. PC and iPad: expected, not tested. | Needs a kernel module built for your phone's **exact** kernel. The release zip has it for the kernel above only. To build it for yours, see [kmod/README.md](kmod/README.md). |
| Computer speaker (USB Audio Class 2) | Mac: accepted it in a short test. PC and iPad: expected, not tested. PlayStation 5: did not accept it (tested). | Phones that launched with Android 12 or later run Google's generic kernel (5.10 or newer), whose configuration builds it in (read from the configurations, not tried on such a phone). Phones updated to Android 12 keep their older kernel, and those vary; the test phone's kernel 4.14 has it. |
| USB audio input (for example an optical adapter plugged into the phone) | Anything with an optical output | Should work on most phones, needs 48 kHz stereo. Not tested. |

The module checks what your phone can do while it installs and prints the result.

## Install

1. Download `airaudio-usb-bridge-<version>.zip` from the [Releases](../../releases) page and copy it to the phone.
2. In the Magisk app: **Modules**, **Install from storage**, pick the zip. Read the check it prints.
3. Reboot.
4. After about a minute, open `http://127.0.0.1:47000/` in a browser on the phone. The page says whether something is connected, whether sound arrives and whether AirAudio reads it, and lists anything to do.
5. On that page tap **Open in AirAudio** (AirAudio 3.1) or **Open in AirAudio at 48 kHz** (AirAudio 3.2 or newer), then **Save** in AirAudio. Choose your speakers in AirAudio and start the stream.
6. Plug the phone into the console or computer and choose it as the sound output. On a PlayStation 5: **Settings**, **Sound**, **Audio Output**, **Output Device**: the phone (it appears as USB headphones), and **Output to Headphones**: **All Audio**.

The full guide, with every setting, message and log file, is in [module/README.md](module/README.md).

## Before you install

- The bridge runs as root and at real-time priority, so the sound keeps flowing while the phone is busy. A guard stops it if one of its threads ever runs half a second without a pause, and the module starts it again.
- Any app on the phone can read the sound from `http://127.0.0.1:47000` and change the bridge's settings, just as the status page does. A web page cannot, and nothing outside the phone can reach it.
- The console speaker is a kernel module. While it was being developed, loading it once made the phone stop answering over adb. The module now notes every load and does not load it again after one that never finished.
- **If the phone stops responding:** hold the power button until it restarts. If it hangs again while starting, start Magisk's safe mode (on many phones: hold volume down while it starts), which starts without modules, and remove this one in the Magisk app.
- **To stop the bridge:** switch the module off in the Magisk app. It stops within about 5 seconds and gives USB back to Android. **To remove it:** remove the module in the Magisk app and reboot.

## Report a problem

Open an issue in this repository. Tap **Copy report** on the status page and paste it into the issue. The report holds the bridge's version, the phone model, the Android and kernel versions, what the phone can do, the bridge's status and settings, and the last lines of its log. It holds no serial numbers, addresses or account names.

## Build from source

- **The bridge** (`bridge/`, Go 1.26): `bridge/build.sh` builds `bridge/out/pcm-bridge-arm64`. Tests: `cd bridge && go test -timeout 60m ./...`. More in [bridge/README.md](bridge/README.md).
- **The phone player** for "Play on this phone" (`bridge/monitor/`, Java): built by `module/build.sh` when it finds a JDK and the Android SDK.
- **The Magisk module** (`module/`): `module/build.sh` builds `module/out/airaudio-usb-bridge-<version>.zip`, reproducibly. `module/test.sh` tests the boot service script.
- **The console speaker kernel module** (`kmod/`): built against your kernel's exact source and symbol checksums. Steps: [kmod/README.md](kmod/README.md).
- **Test tools** for a Mac (`tools/`): a bit-for-bit check of the USB path under load (`usb_stress_check.sh`), a measurement of the whole chain's delay by microphone (`chain_latency.swift`), and the Mac's volume for the phone's speaker (`mac_usb_volume.swift`). If the Mac has more than one USB audio device, set `PHONE_AUDIO` to part of the phone's name.

## License and terms

- The bridge, the Magisk module scripts, the tools and the documentation are under the [PolyForm Noncommercial License 1.0.0](LICENSE), with the required notice in [NOTICE](NOTICE): free for personal, hobby, research and experimental use, and for noncommercial organizations such as schools and charities. Any commercial use needs written permission from the authors; ask in an issue.
- The kernel module in `kmod/` is derived from the Linux kernel's USB audio functions and is under the GNU General Public License, version 2: [kmod/COPYING](kmod/COPYING).
- Use of this project is subject to [DISCLAIMER.md](DISCLAIMER.md).

AirAudio is a separate app with its own terms, and not part of this repository. HomePod and AirPlay are trademarks of Apple Inc., PlayStation is a trademark of Sony Interactive Entertainment, Xbox is a trademark of Microsoft, Google Cast is a trademark of Google LLC. This project is not affiliated with or endorsed by any of them.
