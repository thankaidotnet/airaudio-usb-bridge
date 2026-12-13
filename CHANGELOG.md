# Changelog

## 0.5.8: first public release

### What it does

- Makes a rooted phone a USB speaker for a console or a computer, and serves the sound to AirAudio on the same phone at `http://127.0.0.1:47000/v1/pcm`.
- Console speaker (USB Audio Class 1) through a kernel module built for one kernel, `4.14.284-VantomKernel`. Computer speaker (USB Audio Class 2) where the kernel has it. A USB audio input plugged into the phone where present.
- Serves 44.1 kHz (resampled in the bridge, for AirAudio 3.1) or 48 kHz (the USB sound unchanged, for AirAudio 3.2 and newer).
- A status page at `http://127.0.0.1:47000/` with plain-language status, settings, buttons that open AirAudio with the right address, and **Copy report**.
- Keeps the stream at real time: pauses are filled with silence, late sound is dropped, and the clock difference between the console or computer and the phone is followed.
- AirAudio may replace its own stream when it reconnects; another app cannot take the stream over.
- "Play on this phone": also plays the USB sound on the phone's own speaker or headphones, for checks.
- Runs at real-time priority with a guard against a thread that never pauses, and a separate watcher that records what the bridge was doing if that happens.
- Starts at boot, restarts itself after a stop, and gives USB back to Android when the module is switched off.

### Tested

On one phone (Redmi Note 10 Pro, PixelOS, Android 12L, kernel 4.14, Magisk 31): with a PlayStation 5 and a Mac, with AirAudio 3.1 at 44.1 kHz and AirAudio 3.2 at 48 kHz, playing to HomePods. Everything else is untested.

### Known issues

- **The bridge has been stopped a few times by its own real-time guard** on the test phone, at moments when AirAudio disconnected. The module starts it again within seconds. AirAudio 3.2 reconnects by itself within about 10 seconds; with AirAudio 3.1 you may have to start the stream again. The cause is still being investigated.
- **The watcher may stop the bridge too readily:** it stops the bridge when one of its threads uses at least half a processor for a fifth of a second, which a short burst of normal work could also do. The bridge then starts again as above. In 0.5.8 the watcher cannot be switched off; only its kernel backtrace can (`WATCH_SYSRQ=off`).
- **A blocked write to the bridge's log file could delay its stop** when the real-time guard fires. The kernel still ends it within a second.
- **Older wording in the bridge itself:** the install check's verdict says "Works with: Mac, PC, iPad", and the status page describes the computer speaker as "For a Mac, a PC or an iPad". Only a Mac has been tested; PC and iPad are expected to work.
- **"Play on this phone" adds a long delay** (about a quarter of a second on the test phone) and is meant for checks, not for playing along.
- **HomePods need a latency offset of about 100 ms or more** in AirAudio. Lower settings play nothing or crackle; some crackle at low settings comes from Wi-Fi.
