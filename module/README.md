# AirAudio USB bridge

This Magisk module makes a rooted Android phone a USB speaker. Connect the phone to a computer, tablet or console with a USB cable. It sends its sound to the phone, and AirAudio on the same phone plays it on your HomePods and Cast speakers.

## In short

- **You need:** a rooted phone with Magisk and a 64-bit ARM processor; the AirAudio app on it; a USB cable that carries data. A Mac works with either kind of USB speaker the phone can offer; a PC or an iPad should too, but neither has been tried. Whether a phone can be a USB speaker at all depends on its kernel: phones that launched with Android 12 or later run Google's generic kernel, which builds the computer speaker in (read from its configuration, not tried on such a phone); phones updated to Android 12 keep older kernels, which vary. The install check tells you. A console needs a kernel part made for that phone's exact kernel, and this zip has one for one kernel only (see "Which phones can do what").
- **Tested:** on one phone, a Redmi Note 10 Pro, with a Mac and with a PlayStation 5. Not tested yet: any other phone, any other console, any USB audio input.
- **Install:** Magisk app, **Modules**, **Install from storage**, pick the zip, reboot.
- **Does it work?** Open `http://127.0.0.1:47000/` in a browser on the phone. The page says what is connected, whether sound arrives and whether AirAudio reads it, and lists anything to do.
- **Tell us how it went:** tap **Copy report** on that page and paste it into your message. It holds the bridge's version, the phone model, the Android and kernel versions, what the phone can do, the bridge's status and settings and the last lines of its log; no serial numbers, addresses or account names.
- **Remove it:** Magisk app, **Modules**, remove **AirAudio USB bridge**, reboot.
- **What any app on the phone can do:** read the sound and the report from `http://127.0.0.1:47000`, switch **Play on this phone** on or off, and change the two other settings on the page, which restarts the bridge. The bridge bounds that: it refuses a change in its first 5 seconds, and it starts at most 3 times a minute without waiting. A web page cannot do any of it. Nothing outside the phone can reach it.
- **The console speaker part is a kernel module.** During development, loading it once took this phone's adb down, so the module is careful with it: it notes each load before it starts and does not load it again after one that never finished (the page then says so). If the phone stops responding: hold the power button (on many phones with volume down) until it restarts. If it hangs again while starting, start Magisk's safe mode (on many phones by holding volume down while it starts), which starts without modules, then remove this one in the Magisk app.

The rest of this page is reference.

## What you need

- A phone rooted with Magisk (tested with Magisk 31), with a 64-bit (arm64) processor.
- AirAudio on the same phone.
- A USB cable that carries data, not only power.

## Install

1. Copy `airaudio-usb-bridge-<version>.zip` to the phone.
2. Open the Magisk app. Tap **Modules**, then **Install from storage**, and pick the zip.
3. Read the check that the install prints. It says what this phone can do.
4. Tap **Reboot**.

## After the reboot

Wait about a minute, then open this address in a browser on the phone:

```
http://127.0.0.1:47000/
```

The page shows three lines and updates every second:

- **Console or computer connected**, or **No console or computer connected**, or **USB audio input in use** with its name.
- **Sound is arriving**, with a level for left and right, or **No sound is arriving**.
- **AirAudio is reading**, or **AirAudio is not reading**.

Below them it lists anything you should do, in plain words.

## Connect AirAudio

The quick way: while AirAudio is not reading, the status page shows a button, **Open in AirAudio**. Tap it and AirAudio opens its "Connect audio stream" screen with the address filled in; tap **Save** there (or **Cancel**). It does not start streaming by itself: choose the stream in AirAudio as usual. It has to be tapped on that page: an address typed into the browser does not open the app. **Copy address** next to it puts the plain address on the clipboard.

The second button, **Open in AirAudio at 48 kHz**, does the same but asks AirAudio for the bridge's sound at 48 kHz. Then the sound reaches AirAudio unchanged, and the app converts it for the speakers. It needs AirAudio 3.2 or newer (tried with AirAudio 3.2: clean); AirAudio 3.1 refuses that link, so with 3.1 use the first button, **Open in AirAudio**.

When AirAudio switches its source or reconnects, it opens the new stream a moment before it closes the old one. The bridge serves one stream, but it lets the same app replace its own stream, so that switch works; another app still gets "client attached".

By hand: in AirAudio, choose **Stream URL** and enter:

```
http://127.0.0.1:47000/v1/pcm?rate=44100
```

## Settings

You need none. The two that matter for compatibility are on the status page, under **Settings**: what the phone is on the USB cable, and whether it also offers adb there. It offers only what this phone can do. **Apply** saves them and restarts the bridge; AirAudio's stream stops then, so start it again in AirAudio once the page shows the bridge is back.

The page keeps them in the file `/data/adb/pcm-bridge/config`, which you can also edit with a root file manager or a root shell. It holds lines like these:

```
GADGET=auto
ADB=auto
```

`GADGET` chooses what the phone offers on the USB port:

- `auto` (the default): a console speaker if this phone can be one, otherwise a computer speaker.
- `uac1spk`: the console speaker only.
- `uac2`: the computer speaker only.
- `off`: leave USB alone. Use this if you only use a USB audio input such as an optical adapter.

`ADB` chooses whether the phone also offers adb, the developer connection, on the cable:

- `auto` (the default): only when USB debugging is on in Developer options.
- `keep`: always.
- `off`: never. A console is most likely to accept the speaker alone.

`REQUESTS` is for measuring and can stay out. It sets how many milliseconds of sound the phone keeps ready to take in from the cable, 1 to 64; the default, 64, is also the most the phone's USB sound part can take. While the phone is held up for up to that long, the sound reaches AirAudio a little late instead of with a gap.

`WAIT` can stay out too. It sets how many milliseconds the sound may reach AirAudio late, while the phone catches up after being held up, before the bridge fills in silence instead: 20 to 64, and no more than `REQUESTS`. The default is 40, or `REQUESTS` if that is lower, but never below 20. Waiting longer bridges longer hold-ups without a gap, but the speakers get that sound later. A `WAIT` above `REQUESTS` is ignored and noted in the log.

Any app on the phone can change these settings the way the page does; the worst it can do is change what the phone is on the USB cable (and restart the bridge), or play the sound on the phone too. A web page cannot.

### Play on this phone

The third setting on the page plays the sound from the cable on this phone's own speaker as well, or on headphones or Bluetooth if Android sends media there. It is for checks and experiments, for example to hear whether a console sends sound at all, without AirAudio. AirAudio keeps playing: switching it on or off does not restart the bridge. Its delay is not matched to AirAudio's speakers, so in the same room you hear it as an echo. Its volume is the phone's media volume.

The page then shows a line about it at the top. If it says it is not available on this phone, the reason follows; switching it on again tries again. It is saved in the same file as `MONITOR=on` or `MONITOR=off` (the default). It needs Android 8.0 or later. So far it has been tried on one phone, without sound: it starts, shows on the page, and stops cleanly with the bridge. When it starts, and when sound comes back after a pause, it plays the first sound slightly faster (1 %) for up to about 15 seconds, so that its delay comes down without cutting the sound.

Write each line exactly like this. Lines with spaces around `=`, a space after the value, or a comment after the value are ignored, and `/data/adb/pcm-bridge/service.log` notes the line number. Lines starting with `#` are comments. A change made by editing the file takes effect at the next reboot, or when you switch the module off and on again in the Magisk app; **Apply** on the page restarts the bridge itself.

### The watcher

Next to the bridge, the module runs a small watcher (`pcm-bridge -watch`). It is there because the bridge was stopped by Android's kernel a few times without leaving a reason: when one of the bridge's threads keeps running, using at least half of a processor, for a fifth of a second, the watcher writes down what the bridge was doing and then stops the bridge in a way that makes it print where it was (the bridge then starts again by itself, as after any stop). What it records goes to `/data/adb/pcm-bridge/watch-<time>.log` (the newest five are kept, each at most 512 KiB), and the bridge's own report of where it was to `killed-stderr.log`; when the bridge stops unexpectedly it also saves `watch-<time>-exit.log`. Its own lines are in `watch.log`. It finds the bridge through `pcm-bridge.pid` and `pcm-bridge.exit`, which the module writes next to them. It reads each of the bridge's threads' status ten times a second; on the test phone that cost about 4 % of one processor core. It does not run while the module is switched off. A line `WATCH_SYSRQ=off` in `/data/adb/pcm-bridge/config` stops it from asking the kernel for a backtrace of every processor when it writes a record (on by default for now).

## Which phones can do what

- **Console speaker** (USB Audio Class 1): needs an extra kernel part made for one exact kernel. This zip has it for the Redmi Note 10 Pro with kernel `4.14.284-VantomKernel` only. A PlayStation 5 accepted it: it listed the phone as "USB Headphones (M2101K6G)", with adb kept on the cable, and the sound played through AirAudio on HomePods. The static heard in that test came from the Wi-Fi side (the HomePods asked for many resends), not from the bridge.
- **Computer speaker** (USB Audio Class 2): Phones that launched with Android 12 or later run Google's generic kernel (5.10 or newer), whose configuration builds it in (read from the configurations, not tried on such a phone). Phones updated to Android 12 keep their older kernel, and those vary; the test phone's kernel 4.14 has it. A Mac accepted it in a short test by hand. A PC or an iPad should accept it too: not tested. A PlayStation 5 did not accept it (tested).
- **USB audio input** (an optical adapter, but a USB headset or microphone counts too): plugged into the phone, it should work on most phones. It must offer 48 kHz stereo. Untested.

To find out what your phone can do, read the check from the install. You can run it again from a root shell:

```
/data/adb/modules/airaudio_usb_bridge/bin/pcm-bridge -check
```

## Stop and start the bridge

Switch the module off in the Magisk app: the bridge stops within about 5 seconds and gives USB back to Android. Switch it on again: the bridge starts again. No reboot is needed for either. From a root shell, the same:

```
touch /data/adb/modules/airaudio_usb_bridge/disable      # stop
rm /data/adb/modules/airaudio_usb_bridge/disable         # start again
```

## Uninstall

In the Magisk app, tap **Modules**, remove **AirAudio USB bridge**, and reboot. This also deletes `/data/adb/pcm-bridge`.

## When the phone is busy

When the phone is very busy, for example with a game or other heavy apps running at the same time, it can miss bits of the sound coming in over the cable. You hear short dropouts. The status page then says "Sound from the console or computer arrived with gaps", and its details at the bottom count them. Close apps that work hard in the background, and keep the phone cool.

## If something is wrong

- **The page does not open.** Wait a minute after the reboot. Check that the module is switched on in the Magisk app. Read the logs (see below).
- **"No console or computer is connected to the USB port."** Use a cable that carries data. On a Mac, click **Allow** when it asks to allow the accessory to connect.
- **"Connected, but no sound is arriving."** On the console or computer, choose the phone as the sound output. On a PlayStation: set **Output Device** to the USB device and **Output to Headphones** to **All Audio**.
- **"This phone cannot be a console speaker."** A Mac still works with the computer speaker; a PC or an iPad should too (not tested). For a console, an optical adapter plugged into the phone is the way (not tested).
- **"USB debugging is on, so the phone also offers adb on the cable."** If a console does not accept the speaker, set **adb, the developer connection, on the cable** to **Never** under Settings on the page and tap Apply (the bridge restarts), or turn USB debugging off in Developer options.
- **"USB is set to file transfer on the phone, so the speaker is off."** You or Android chose another USB mode. Pull down the notification shade, tap the USB notification, and choose **No data transfer**. The speaker comes back once USB has stayed unchanged for about 6 seconds. If USB was changed several times in a row, the bridge waits longer, up to 5 minutes.
- **"The phone's USB system stopped answering."** Restart the phone.
- **"AirAudio is not reading."** Tap **Open in AirAudio** on the status page, or enter the Stream URL in AirAudio as shown above. After the bridge has restarted, stop and start the stream in AirAudio once: it does not reconnect by itself.
- **"This phone's sound driver holds only … ms of sound … so sound may click when the phone is busy."** This phone's USB sound part takes less sound at a time than the bridge would like, and the bridge made do with it. It works; when the phone is very busy, short clicks are more likely. Nothing to set.
- **"Sound from the console or computer arrived with gaps."** The phone is too busy to take in all the sound. See "When the phone is busy" above.
- **The bridge restarts by itself, and `pcm-bridge.log` says "a real-time thread ran for 500ms without pausing; stopping so that it cannot hold up the phone".** It stopped itself so that it could not hold up the phone. The boot service started it again. If this happens again and again, report it with the log.

## If something goes wrong

- **Switch the module off** in the Magisk app. That stops the bridge within about 5 seconds and gives USB back to Android. From a root shell: `touch /data/adb/modules/airaudio_usb_bridge/disable`.
- **The logs** are in `/data/adb/pcm-bridge/`: `service.log` and `service.log.1` (starts, stops, the kernel part, ignored settings; local time), `pcm-bridge.log` and `pcm-bridge.log.1` (the bridge itself; its times are UTC), `last-stderr.log` and `last-stderr.log.1` (anything the bridge printed before its own log opened, for the last two starts, and the line and goroutine dump of a stop at the real-time limit), and `killed-stderr.log` (the same file from the last run that ended by a signal or stopped at the real-time limit, which `service.log` notes).
- **The kernel part.** Before loading the console speaker part, the bridge writes `/data/adb/pcm-bridge/kmod-loading` and removes it once the load has finished. If the file cannot be written, the part is not loaded. If the phone went down during the load, the file is still there at the next start, the bridge does not load the part again, and the status page says so. Delete the file, or install the module again, and restart the phone to try once more.
- **Reaching the phone.** With `ADB=off`, or with USB debugging off, the cable carries only the speaker, so adb over USB does not work while the bridge runs. Switch the module off to get adb back, or use adb over Wi-Fi.
- **Last resort.** If the phone does not start properly, start it in Android's safe mode. On many phones: hold Volume down while it starts. Magisk then starts with every module switched off. Remove the module in the Magisk app and restart.
