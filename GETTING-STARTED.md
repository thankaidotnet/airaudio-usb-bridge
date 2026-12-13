# Getting started: step by step

This guide is for people who have never rooted a phone. It takes you from a normal Android phone to game or computer sound playing on your HomePods or Cast speakers.

> **Read [DISCLAIMER.md](DISCLAIMER.md) first.** Unlocking and rooting can erase your phone, void its warranty, or stop it from starting. Use a spare phone if you can, not the phone you rely on every day.

**Time:** about 1 to 3 hours the first time, most of it for unlocking and rooting. Some phone makers make you wait days before you can unlock.

**Stuck at any step?** See "Get help" at the end. It has a prompt you can give an AI assistant.

## Step 1: Check your phone

You need all of these:

- An Android phone with a 64-bit processor. Almost every phone from 2017 or later has one.
- Android 10 or later for AirAudio 3.2 (Android 12L or later for AirAudio 3.1).
- A bootloader that can be unlocked. Many phones sold by US carriers cannot be unlocked at all. Search the web for "*your phone model* unlock bootloader" to find out.
- A USB cable that carries data, not only power.

What it can do with your console or computer depends on the phone's kernel:

- **Mac, PC or iPad:** expected to work as a "computer speaker" on most phones that launched with Android 12 or later (they run Google's generic kernel), and on some older phones. The install check in step 6 tells you. Tested only with a Mac, on one phone.
- **PlayStation 5:** needs a "console speaker" kernel module built for your phone's exact kernel. The release has one for a single phone (Redmi Note 10 Pro with PixelOS). For any other phone, someone has to build it first, which is an advanced task: see [kmod/README.md](kmod/README.md).
- **Xbox:** not expected to work.

## Step 2: Back up

Unlocking the bootloader in the next step usually **erases everything** on the phone. Back up photos, chats, two-factor authentication apps and anything else you need before you go on.

## Step 3: Unlock the bootloader

This is different for every phone maker. Use your maker's official instructions, and the forum for your exact model on [XDA Forums](https://xdaforums.com/). Some examples of what to expect:

- **Google Pixel:** turn on OEM unlocking in Developer options, then run `fastboot flashing unlock` from a computer.
- **Xiaomi:** apply with your Mi account and use the official Mi Unlock tool. There is often a waiting period of several days.
- **Samsung:** turn on OEM unlocking in Developer options. Many US models cannot be unlocked.

**Never relock** the bootloader while the phone runs modified software: that can make it impossible to start.

## Step 4: Root with Magisk

Follow the official Magisk installation guide: [topjohnwu.github.io/Magisk/install.html](https://topjohnwu.github.io/Magisk/install.html). In short: you get the boot image of your exact phone software, patch it with the Magisk app, and flash the patched image. Test it with `fastboot boot` first if your phone allows it.

When it worked, the Magisk app shows a version number next to "Magisk".

## Step 5: Install AirAudio

Install [AirAudio](https://play.google.com/store/apps/details?id=net.thankai.airaudiostream) from the Play Store. Open it once and check that it finds your HomePods or Cast speakers and can play to them.

## Step 6: Install the bridge

1. Download `airaudio-usb-bridge-<version>.zip` from this project's **Releases** page, on the phone.
2. Open the Magisk app, tap **Modules**, then **Install from storage**, and pick the zip.
3. Read the check it prints. It tells you what your phone can be: a console speaker, a computer speaker, or neither. Take a screenshot.
4. Tap **Reboot**.

## Step 7: Connect AirAudio to the bridge

1. About a minute after the reboot, open `http://127.0.0.1:47000/` in a browser on the phone. This page is the bridge's status page.
2. Tap **Open in AirAudio** (or **Open in AirAudio at 48 kHz** if you have AirAudio 3.2 or newer).
3. AirAudio opens a "Connect audio stream" screen. Tap **Save**.
4. In AirAudio, choose your speakers and start the stream.

## Step 8: Connect your console or computer

1. Plug the phone into the console or computer with the data cable.
2. Choose the phone as the sound output:
   - **PlayStation 5:** **Settings**, **Sound**, **Audio Output**, **Output Device**: the phone (it shows as USB headphones). Set **Output to Headphones** to **All Audio**.
   - **Mac:** **System Settings**, **Sound**, **Output**.
   - **Windows:** **Settings**, **System**, **Sound**, **Output**.
3. Play something. The status page should say "Sound is arriving", and you should hear it on your speakers.
4. If the sound crackles, raise AirAudio's latency setting a little. 150 ms worked well in testing.

## If something goes wrong

- **The status page lists a problem:** it says what to do in plain words.
- **You want to stop the bridge:** switch the module off in the Magisk app.
- **The phone stops responding:** hold the power button until it restarts.
- **The phone will not start properly:** start Magisk's safe mode. On many phones that means holding volume down while it starts. Magisk then starts with all modules switched off, and you can remove this one in the Magisk app.
- **More detail:** the full guide is [module/README.md](module/README.md).

## Get help

### From an AI assistant

Copy the prompt below into an AI assistant such as ChatGPT, Claude or Gemini. Fill in the parts in angle brackets first. If the bridge is already installed, tap **Copy report** on the status page and paste the report where it says so. The report holds no serial numbers, addresses or account names; still, never paste your phone's IMEI or serial number, passwords or unlock codes into an AI chat.

```text
I want to use the "AirAudio USB bridge" Magisk module, which turns a rooted
Android phone into a USB speaker for a game console or computer and passes the
sound to the AirAudio app, which plays it on HomePods and Cast speakers.

My phone: <maker and model, for example "Google Pixel 7">
Android version: <for example 14>
Is the bootloader unlocked? <yes / no / not sure>
Is the phone rooted with Magisk? <yes, Magisk version ... / no>
What I want to connect: <PlayStation 5 / Mac / Windows PC / iPad>
Where I am stuck: <describe the step and what you see, including any error message>

<If the bridge is installed: paste the text from "Copy report" here>

Please help me step by step:
- Explain each step in plain words before I do it, and wait for me to confirm
  it worked before the next one.
- Before any step that can erase data, stop the phone from starting, or void
  the warranty, warn me clearly and tell me how to back up or undo it.
- Do not guess commands, files or tools for my phone model. If you are not
  sure, say so and tell me what to search for, for example my phone's forum
  on XDA Forums.
- Never tell me to relock the bootloader, to flash anything other than the
  boot image, or to erase or format partitions such as persist, modem, efs or
  nvram.
- If the report shows what is wrong, explain it before suggesting a fix.
```

### From people

Open an issue in this project's repository. Say what you tried, and paste the text from **Copy report**.
