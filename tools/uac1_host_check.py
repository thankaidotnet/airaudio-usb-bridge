#!/usr/bin/python3 -I
"""Stand in for a PlayStation: check the phone as a USB Audio Class 1.0 speaker.

Reads the phone's USB descriptors over libusb and compares the audio function
byte by byte with a USB speaker that is known to work on a PS5 (reference
below), then sends the class requests a Class 1 host sends and checks that
each one is answered.

Run on the Mac with the gadget up (tools/gadget_audio.sh up uac1spk):

    /usr/bin/python3 -I tools/uac1_host_check.py

Needs libusb (brew install libusb). Needs no root. Exit status 0 when every
check passes.

It does not send SET_INTERFACE: macOS owns the audio interfaces, and playing
sound through the Mac's audio output selects the streaming setting for real.
"""

import argparse
import ctypes
import ctypes.util
import struct
import sys

# Reference: X-F1REBALL-X/HearBridge-PS5 at commit 8f6e0f741abb,
# tools/esp32-sink/components/usb_in/usb_descriptors.c, with TinyUSB's
# TUD_AUDIO10_DESC_* macros expanded. A full-speed ESP32 speaker that a PS5
# accepts. Each entry is a descriptor name, its field names with sizes, and
# its bytes.
REFERENCE = [
    ("audio control interface",
     "bLength:1 bDescriptorType:1 bInterfaceNumber:1 bAlternateSetting:1 bNumEndpoints:1 "
     "bInterfaceClass:1 bInterfaceSubClass:1 bInterfaceProtocol:1 iInterface:1",
     "09 04 00 00 00 01 01 00 04"),
    ("audio control header",
     "bLength:1 bDescriptorType:1 bDescriptorSubtype:1 bcdADC:2 wTotalLength:2 "
     "bInCollection:1 baInterfaceNr:1",
     "09 24 01 00 01 2b 00 01 01"),
    ("input terminal (USB streaming)",
     "bLength:1 bDescriptorType:1 bDescriptorSubtype:1 bTerminalID:1 wTerminalType:2 "
     "bAssocTerminal:1 bNrChannels:1 wChannelConfig:2 iChannelNames:1 iTerminal:1",
     "0c 24 02 01 01 01 00 02 03 00 00 00"),
    ("feature unit (mute, volume)",
     "bLength:1 bDescriptorType:1 bDescriptorSubtype:1 bUnitID:1 bSourceID:1 bControlSize:1 "
     "bmaControls0:2 bmaControls1:2 bmaControls2:2 iFeature:1",
     "0d 24 06 02 01 02 03 00 03 00 03 00 00"),
    ("output terminal (speaker)",
     "bLength:1 bDescriptorType:1 bDescriptorSubtype:1 bTerminalID:1 wTerminalType:2 "
     "bAssocTerminal:1 bSourceID:1 iTerminal:1",
     "09 24 03 03 01 03 00 02 00"),
    ("streaming interface, idle setting",
     "bLength:1 bDescriptorType:1 bInterfaceNumber:1 bAlternateSetting:1 bNumEndpoints:1 "
     "bInterfaceClass:1 bInterfaceSubClass:1 bInterfaceProtocol:1 iInterface:1",
     "09 04 01 00 00 01 02 00 00"),
    ("streaming interface, active setting",
     "bLength:1 bDescriptorType:1 bInterfaceNumber:1 bAlternateSetting:1 bNumEndpoints:1 "
     "bInterfaceClass:1 bInterfaceSubClass:1 bInterfaceProtocol:1 iInterface:1",
     "09 04 01 01 01 01 02 00 00"),
    ("streaming general",
     "bLength:1 bDescriptorType:1 bDescriptorSubtype:1 bTerminalLink:1 bDelay:1 wFormatTag:2",
     "07 24 01 01 01 01 00"),
    ("format type I (48 kHz 16-bit stereo)",
     "bLength:1 bDescriptorType:1 bDescriptorSubtype:1 bFormatType:1 bNrChannels:1 "
     "bSubframeSize:1 bBitResolution:1 bSamFreqType:1 tSamFreq:3",
     "0b 24 02 01 02 02 10 01 80 bb 00"),
    ("audio endpoint",
     "bLength:1 bDescriptorType:1 bEndpointAddress:1 bmAttributes:1 wMaxPacketSize:2 "
     "bInterval:1 bRefresh:1 bSynchAddress:1",
     "09 05 01 09 c4 00 01 00 00"),
    ("audio endpoint, class part",
     "bLength:1 bDescriptorType:1 bDescriptorSubtype:1 bmAttributes:1 bLockDelayUnits:1 "
     "wLockDelay:2",
     "07 25 01 01 00 00 00"),
]

# Fields a host reads rather than expects: numbering and string indexes. They
# may differ from the reference, within the rules checked in check_numbering.
NUMBERING = {"bInterfaceNumber", "baInterfaceNr", "iInterface", "bEndpointAddress", "bInterval"}

FEATURE_UNIT = 2
FU_MUTE, FU_VOLUME = 1, 2
EP_SAMPLING_FREQ = 1
SET_CUR, GET_CUR, GET_MIN, GET_MAX, GET_RES = 0x01, 0x81, 0x82, 0x83, 0x84
RATE = 48000

SPEEDS = {1: "low", 2: "full", 3: "high", 4: "super", 5: "super-plus"}
ERRORS = {-1: "I/O error", -3: "access denied", -4: "no device", -7: "timeout",
          -8: "overflow", -9: "stall"}
STALL = -9


class UsbError(Exception):
    def __init__(self, code):
        super().__init__(ERRORS.get(code, "libusb error %d" % code))
        self.code = code


class Device:
    def __init__(self, vid, pids):
        self.lib = self._load()
        self.ctx = ctypes.c_void_p()
        if self.lib.libusb_init(ctypes.byref(self.ctx)):
            sys.exit("libusb_init failed")
        self.handle = None
        for pid in pids:
            self.handle = self.lib.libusb_open_device_with_vid_pid(self.ctx, vid, pid)
            if self.handle:
                self.pid = pid
                break
        if not self.handle:
            sys.exit("no device %04x:%s. Is the gadget up, and did macOS get its Allow click?"
                     % (vid, "/".join("%04x" % pid for pid in pids)))
        self.speed = self.lib.libusb_get_device_speed(self.lib.libusb_get_device(self.handle))

    @staticmethod
    def _load():
        for path in ("/opt/homebrew/lib/libusb-1.0.dylib", "/usr/local/lib/libusb-1.0.dylib",
                     ctypes.util.find_library("usb-1.0")):
            if not path:
                continue
            try:
                lib = ctypes.CDLL(path)
            except OSError:
                continue
            pointer = ctypes.c_void_p
            lib.libusb_init.argtypes = [ctypes.POINTER(pointer)]
            lib.libusb_exit.argtypes = [pointer]
            lib.libusb_open_device_with_vid_pid.restype = pointer
            lib.libusb_open_device_with_vid_pid.argtypes = [pointer, ctypes.c_uint16, ctypes.c_uint16]
            lib.libusb_get_device.restype = pointer
            lib.libusb_get_device.argtypes = [pointer]
            lib.libusb_get_device_speed.argtypes = [pointer]
            lib.libusb_close.argtypes = [pointer]
            lib.libusb_control_transfer.argtypes = [
                pointer, ctypes.c_uint8, ctypes.c_uint8, ctypes.c_uint16, ctypes.c_uint16,
                ctypes.POINTER(ctypes.c_ubyte), ctypes.c_uint16, ctypes.c_uint]
            return lib
        sys.exit("libusb-1.0 not found. Install it with: brew install libusb")

    def close(self):
        self.lib.libusb_close(self.handle)
        self.lib.libusb_exit(self.ctx)

    def read(self, request_type, request, value, index, length):
        buffer = (ctypes.c_ubyte * length)()
        count = self.lib.libusb_control_transfer(
            self.handle, request_type, request, value, index, buffer, length, 1000)
        if count < 0:
            raise UsbError(count)
        return bytes(buffer[:count])

    def write(self, request_type, request, value, index, data):
        buffer = (ctypes.c_ubyte * len(data)).from_buffer_copy(data)
        count = self.lib.libusb_control_transfer(
            self.handle, request_type, request, value, index, buffer, len(data), 1000)
        if count < 0:
            raise UsbError(count)

    def descriptor(self, kind, length):
        return self.read(0x80, 0x06, kind << 8, 0, length)

    def configuration(self, kind):
        total = struct.unpack_from("<H", self.descriptor(kind, 9), 2)[0]
        return self.descriptor(kind, total)


class Report:
    def __init__(self):
        self.failed = 0

    def check(self, passed, text):
        print("%s  %s" % ("PASS" if passed else "FAIL", text))
        if not passed:
            self.failed += 1
        return passed

    @staticmethod
    def note(text):
        print("note  %s" % text)


def split(configuration):
    """Cut a configuration descriptor into its descriptors, config header first."""
    parts, offset = [], 0
    while offset + 2 <= len(configuration):
        length = configuration[offset]
        if length < 2:
            break
        parts.append(configuration[offset:offset + length])
        offset += length
    return parts


def fields(layout, data):
    """Yield (field name, bytes) for a descriptor, by the reference layout."""
    offset = 0
    for item in layout.split():
        name, size = item.split(":")
        yield name, data[offset:offset + int(size)]
        offset += int(size)


def find_audio(parts):
    """Index of the audio control interface descriptor."""
    for index, part in enumerate(parts):
        if len(part) == 9 and part[1] == 4 and part[5] == 1 and part[6] == 1:
            return index
    return None


def compare(report, label, configuration, speed):
    """Compare the audio function inside one configuration with the reference."""
    parts = split(configuration)
    start = find_audio(parts)
    if not report.check(start is not None, "%s: has an audio control interface" % label):
        return None
    audio = parts[start:start + len(REFERENCE)]
    got = b"".join(audio)
    reference = bytes.fromhex("".join(entry[2] for entry in REFERENCE))
    shape = [(part[0], part[1]) for part in audio]
    wanted = [(bytes.fromhex(entry[2])[0], bytes.fromhex(entry[2])[1]) for entry in REFERENCE]
    if not report.check(shape == wanted,
                        "%s: same 11 descriptors in the same order as the reference" % label):
        print("        got       %s" % got.hex(" "))
        print("        reference %s" % reference.hex(" "))
        return None

    seen, strict, numbering = {}, [], []
    for (name, layout, expected), part in zip(REFERENCE, audio):
        pairs = zip(fields(layout, part), fields(layout, bytes.fromhex(expected)))
        for (field, value), (_, wanted_value) in pairs:
            seen.setdefault(field, []).append(value)
            if value == wanted_value:
                continue
            line = "%s.%s is %s, reference %s" % (name, field, value.hex(), wanted_value.hex())
            (numbering if field in NUMBERING else strict).append(line)
    report.check(not strict, "%s: every format, topology and endpoint field equals the reference"
                 % label)
    for line in strict:
        print("        %s" % line)

    control, idle, active = (value[0] for value in seen["bInterfaceNumber"])
    address = seen["bEndpointAddress"][0][0]
    interval = seen["bInterval"][0][0]
    report.check(idle == active and idle != control and seen["baInterfaceNr"][0][0] == idle,
                 "%s: control interface %d names streaming interface %d" % (label, control, idle))
    report.check(address & 0x80 == 0 and address & 0x0f,
                 "%s: endpoint 0x%02x is an OUT endpoint" % (label, address))
    # One millisecond is bInterval 1 at full speed and 4 at high speed (125 us * 2^3).
    wanted_interval = 4 if speed == "high" else 1
    report.check(interval == wanted_interval,
                 "%s: bInterval %d is 1 ms at %s speed" % (label, interval, speed))
    if got == reference:
        report.note("%s: all %d bytes equal the reference" % (label, len(reference)))
    for line in numbering:
        report.note("%s: %s" % (label, line))

    after = parts[start + len(REFERENCE):]
    others = [part for part in after if part[1] == 4]
    shared = [part[2] for part in after if part[1] == 5 and part[2] & 0x0f == address & 0x0f]
    total = parts[0][4]
    if others:
        report.note("%s: %d interfaces, the audio function plus class %02x/%02x/%02x "
                    "(adb is ff/42/01). A console sees the audio-only gadget: up uac1spk noadb"
                    % (label, total, others[0][5], others[0][6], others[0][7]))
    else:
        report.check(total == 2, "%s: audio only, 2 interfaces, as a console sees it" % label)
    return control, address, shared


def expect_stall(report, text, action):
    try:
        action()
    except UsbError as error:
        return report.check(error.code == STALL, "%s: refused with a %s" % (text, error))
    return report.check(False, "%s: was accepted, a stall was expected" % text)


def requests(report, device, control, address, shared):
    """Send what a Class 1 host sends to a speaker."""
    unit = FEATURE_UNIT << 8 | control

    def answered(text, action):
        """Run one exchange. A stall or timeout on a valid request is a failure."""
        try:
            return action()
        except UsbError as error:
            report.check(False, "%s: %s" % (text, error))
            return None

    def volume(request, channel):
        data = device.read(0xa1, request, FU_VOLUME << 8 | channel, unit, 2)
        return struct.unpack("<h", data)[0] / 256 if len(data) == 2 else None

    def mute(channel):
        data = device.read(0xa1, GET_CUR, FU_MUTE << 8 | channel, unit, 1)
        return data[0] if len(data) == 1 else None

    for channel, name in enumerate(("master", "left", "right")):
        got = answered("%s volume" % name, lambda: tuple(
            volume(request, channel) for request in (GET_MIN, GET_MAX, GET_RES)))
        if got is not None:
            report.check(got == (-90.0, 0.0, 1.0),
                         "%s volume range %s dB, reference (-90, 0, 1)" % (name, got))
        current = answered("%s volume now" % name, lambda: volume(GET_CUR, channel))
        if current is not None:
            report.check(-90 <= current <= 0, "%s volume now %.1f dB" % (name, current))
        state = answered("%s mute" % name, lambda: mute(channel))
        if state is not None:
            report.check(state in (0, 1), "%s mute now %d" % (name, state))

    def set_and_read_back():
        before_volume, before_mute = volume(GET_CUR, 0), mute(0)
        device.write(0x21, SET_CUR, FU_VOLUME << 8, unit, struct.pack("<h", -20 * 256))
        device.write(0x21, SET_CUR, FU_MUTE << 8, unit, b"\x01")
        result = volume(GET_CUR, 0), mute(0)
        device.write(0x21, SET_CUR, FU_VOLUME << 8, unit, struct.pack("<h", int(before_volume * 256)))
        device.write(0x21, SET_CUR, FU_MUTE << 8, unit, bytes([before_mute]))
        return result, (volume(GET_CUR, 0), mute(0)) == (before_volume, before_mute)

    got = answered("set volume and mute", set_and_read_back)
    if got is not None:
        report.check(got[0] == (-20.0, 1), "set master volume -20 dB and mute, read back %s" % (got[0],))
        report.check(got[1], "master volume and mute put back as they were")

    rate = struct.pack("<I", RATE)[:3]

    def set_rate():
        device.write(0x22, SET_CUR, EP_SAMPLING_FREQ << 8, address, rate)
        return device.read(0xa2, GET_CUR, EP_SAMPLING_FREQ << 8, address, 3)

    if shared:
        # Seen on the phone: adbd logs the request and acknowledges it with no data.
        report.note("sampling rate request not checked. Endpoint 0x%02x of the other function "
                    "has the same number as audio endpoint 0x%02x. The kernel hands endpoint "
                    "requests to adb's FunctionFS first, and that matches by number, not by "
                    "direction. Check it on the audio-only gadget: up uac1spk noadb"
                    % (shared[0], address))
    else:
        got = answered("set sampling rate %d on endpoint 0x%02x" % (RATE, address), set_rate)
        if got is not None:
            report.check(got == rate, "set sampling rate %d on endpoint 0x%02x, read back %d"
                         % (RATE, address, int.from_bytes(got, "little")))

    expect_stall(report, "read from a unit that does not exist",
                 lambda: device.read(0xa1, GET_CUR, FU_VOLUME << 8, 9 << 8 | control, 2))
    expect_stall(report, "read a control the unit does not have",
                 lambda: device.read(0xa1, GET_CUR, 7 << 8, unit, 2))
    if not shared:
        try:
            device.write(0x22, SET_CUR, EP_SAMPLING_FREQ << 8, address, struct.pack("<I", 44100)[:3])
            report.note("a rate that is not advertised (44100) is accepted")
        except UsbError as error:
            report.note("a rate that is not advertised (44100) gets a %s. The reference accepts "
                        "and ignores it. A host has no reason to send it" % error)
    got = answered("device status after the refused requests",
                   lambda: (device.read(0x80, 0x00, 0, 0, 2), volume(GET_CUR, 0)))
    if got is not None:
        report.check(len(got[0]) == 2 and got[1] is not None,
                     "the device still answers after the refused requests")


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    parser.add_argument("--vid", type=lambda text: int(text, 16), default=0x1d6b)
    parser.add_argument("--pid", type=lambda text: int(text, 16), action="append",
                        help="hex product id. Default: 0105 (with adb), then 0101 (audio only)")
    parser.add_argument("--dump", action="store_true", help="print the raw descriptors")
    arguments = parser.parse_args()

    device = Device(arguments.vid, arguments.pid or [0x0105, 0x0101])
    report = Report()
    try:
        speed = SPEEDS.get(device.speed, "unknown")
        print("device %04x:%04x at %s speed" % (arguments.vid, device.pid, speed))

        header = device.descriptor(1, 18)
        report.check(len(header) == 18 and header[4:7] == b"\x00\x00\x00",
                     "device class 00/00/00: the class is declared per interface, as Class 1 does")
        report.check(len(header) == 18 and header[17] == 1, "one configuration")

        active = device.configuration(2)
        if arguments.dump:
            print("device        %s" % header.hex(" "))
            print("configuration %s" % active.hex(" "))
        found = compare(report, "at %s speed" % speed, active, speed)

        if speed == "high":
            # A high-speed device also reports the descriptors it would use on a
            # full-speed port. That is the speed of the reference device.
            try:
                other = device.configuration(7)
            except UsbError as error:
                report.check(False, "full-speed descriptors: %s" % error)
            else:
                if arguments.dump:
                    print("other speed   %s" % other.hex(" "))
                compare(report, "at full speed (as reported)", other, "full")

        if found:
            requests(report, device, *found)
    finally:
        device.close()

    print("%d check%s failed" % (report.failed, "" if report.failed == 1 else "s")
          if report.failed else "all checks passed")
    return 1 if report.failed else 0


if __name__ == "__main__":
    sys.exit(main())
