# pcm-bridge

`pcm-bridge` is the program inside the Magisk module. It runs on the phone as root. It sets the phone up as a USB speaker, captures the sound the console or computer sends over USB, and serves it to AirAudio on the same phone at `http://127.0.0.1:47000/v1/pcm`. It also serves the status page, the settings and a report.

For installing and using the module, see [../module/README.md](../module/README.md). This page is for building, testing and changing the bridge.

## Build

Go 1.26. From this folder:

```sh
./build.sh        # out/pcm-bridge-arm64, a static binary for 64-bit ARM Linux (Android)
```

The phone player for "Play on this phone" (`monitor/`, Java) is built by `../module/build.sh` when it finds a JDK and the Android SDK, or by `monitor/build.sh`.

## Test

```sh
go test -timeout 60m ./...
```

The whole suite runs on a Mac or a Linux computer. Some tests run only on Linux as root, because they need real-time scheduling, `RLIMIT_RTTIME` or `/proc`; build them for the phone with `GOOS=linux GOARCH=arm64 go test -c -o pcm-bridge-test` and run the binary there as root, for example `./pcm-bridge-test -test.run 'Realtime|Watcher' -test.v`. `monitor/LevelTest.java` tests the phone player's level rule with plain Java.

## Run

On the phone the boot service in `../module/service.sh` starts the bridge with the settings from `/data/adb/pcm-bridge/config`. By hand, as root:

```sh
pcm-bridge -check                                  # what this phone can do, then exit
pcm-bridge -gadget auto -wake-lock                 # set up USB and serve
pcm-bridge -source tone -listen 127.0.0.1:47001    # a test tone, no USB, on another port
```

`pcm-bridge -h` lists every flag. The main ones:

| Flag | Default | What it does |
| --- | --- | --- |
| `-gadget` | `off` | What the phone offers on the USB port: `off` (touch nothing), `auto`, `uac1spk` (console speaker, needs the kernel module) or `uac2` (computer speaker). |
| `-gadget-adb` | `auto` | adb next to the speaker: `auto` (when USB debugging is on), `keep` or `off`. |
| `-gadget-requests` | 64 | USB requests the speaker keeps queued, 1 to 64; each holds 1 ms of sound. The ALSA buffer is derived from it. |
| `-wait` | 40 ms | How far behind real time the stream may fall while late sound can still arrive, before the bridge fills in silence. |
| `-listen` | `127.0.0.1:47000` | Loopback address and port. Only loopback addresses are accepted. |
| `-source` | `alsa` | `alsa`, or `tone` and `file` for tests. |
| `-rt-priority` | 10 | Real-time priority of every thread for the `alsa` source; 0 for normal scheduling. |
| `-rt-limit` | 500 ms | Stop when a real-time thread runs this long without pausing; the kernel kills at twice that. |
| `-monitor` | `off` | Also play the sound on the phone's own speaker ("Play on this phone"), with `-monitor-jar`. |
| `-config` | none | The boot service's config file; the status page then offers its settings. |
| `-log-file` | none | Log to this file, about 1 MiB with one previous file kept. |
| `-watch` | off | Run as the watcher, a separate process that records what a daemon thread was doing if it ever runs without pausing. The boot service starts it. |

## HTTP

Every request must use `Host: 127.0.0.1:<port>` or `localhost:<port>`.

| Path | What |
| --- | --- |
| `/` | The status page. |
| `/v1/pcm?rate=44100` or `?rate=48000` | The sound as an endless WAV stream, 16-bit stereo. 48000 is the USB sound unchanged; 44100 is resampled in the bridge. One reader at a time; a second one gets `409`, except a new request from the same Android app, which replaces its own older stream. |
| `/v1/status` | Status as JSON: USB, source, input gaps, stream timing, counters, the phone player. |
| `/v1/settings` | `GET` the settings; `POST` changes them (JSON, with the token from `GET`, from the page's own origin). |
| `/v1/report` | The text behind "Copy report". It holds no serial numbers, addresses or account names. |

## Files

| File | What |
| --- | --- |
| `main.go` | Flags, start, stop, the real-time guard. |
| `audio.go`, `alsa_*.go`, `cards.go` | ALSA capture and finding the sound card. |
| `ring.go`, `http.go`, `stream.go` | The capture ring, the HTTP server and the stream writer that keeps the stream at real time. |
| `resample.go`, `surround.go` | 48 to 44.1 kHz resampling; an optional 5.1 layout. |
| `gadget*.go`, `bounded.go` | USB gadget setup through configfs, with time limits on every step. |
| `takeover.go` | Same-app takeover of the stream. |
| `settings.go`, `status.go`, `status.html`, `check.go` | Settings, status, the page, the phone check. |
| `monitor*.go`, `monitor/` | "Play on this phone": the tap in the bridge and the Java player. |
| `watch*.go`, `threads.go` | The watcher process and the look at the threads when the real-time guard fires. |
| `rt_*.go`, `wakelock.go`, `logfile.go`, `gaps.go` | Real-time scheduling, wake lock, log file, the input gap meter. |
| `tap/` | A small client for measuring the input path. |

## Tested

On one phone (Redmi Note 10 Pro, Android 12L, kernel 4.14) with a Mac and a PlayStation 5, and with AirAudio 3.1 at 44.1 kHz and AirAudio 3.2 at 48 kHz. Everything else is untested.
