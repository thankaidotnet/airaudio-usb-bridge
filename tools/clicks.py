#!/usr/bin/python3 -I
"""Click signal for the input-path test, and the report on what came back.

    clicks.py generate <seconds>              raw 48 kHz 16-bit stereo on stdout
    clicks.py report <bridge log> <tap log> <seconds>

A click is one sample at high level on both channels. Clicks are SPACING
frames apart, which is half a second plus 137 frames, so they land at
changing places inside the daemon's 240-frame reads.

The report needs only clocks on the phone. pcm-bridge -trace logs each click
with the phone's clock just after the read that carried it. bridge/tap logs
the same click when an HTTP client on the phone has it. tools/click_test.sh
runs the whole test.
"""

import re
import struct
import sys

RATE = 48000
SPACING = RATE // 2 + 137
FIRST = RATE
LEVEL = 28000
TAIL = 2 * RATE  # silence after the last click: players cut the end short


def click_count(seconds):
    last = seconds * RATE - TAIL
    return 0 if last <= FIRST else (last - 1 - FIRST) // SPACING + 1


def generate(seconds):
    out = sys.stdout.buffer
    click = struct.pack("<hh", LEVEL, LEVEL)
    clicks = {FIRST + index * SPACING for index in range(click_count(seconds))}
    for second in range(seconds):
        block = bytearray(RATE * 4)
        for frame in range(second * RATE, (second + 1) * RATE):
            if frame in clicks:
                block[(frame - second * RATE) * 4:(frame - second * RATE) * 4 + 4] = click
        try:
            out.write(block)
        except BrokenPipeError:
            return 0
    return 0


def percentile(ordered, fraction):
    return ordered[min(len(ordered) - 1, max(0, round(fraction * len(ordered)) - 1))]


def line(name, values):
    ordered = sorted(values)
    print("  %-40s median %5.2f  p95 %5.2f  max %5.2f ms"
          % (name, percentile(ordered, 0.5), percentile(ordered, 0.95), ordered[-1]))


def report(bridge_log, tap_log, seconds):
    bridge = open(bridge_log, errors="replace").read()
    traces = [tuple(map(int, match.groups())) for match in re.finditer(
        r"trace boottime_ns=(\d+) frame=(\d+) period_start=(\d+) period_frames=(\d+)", bridge)]
    taps = [tuple(map(int, match.groups())) for match in re.finditer(
        r"tap boottime_ns=(\d+) frame=(\d+) read_frames=(\d+)", open(tap_log, errors="replace").read())]
    expected = click_count(seconds)
    failed = 0

    def check(passed, text):
        nonlocal failed
        print("%s  %s" % ("PASS" if passed else "FAIL", text))
        failed += not passed

    check(len(traces) == expected, "clicks captured from USB: %d of %d sent" % (len(traces), expected))
    check(len(taps) == expected, "clicks received by the HTTP client: %d of %d sent" % (len(taps), expected))

    gaps = [later[1] - earlier[1] for earlier, later in zip(traces, traces[1:])]
    wrong = [(index, gap) for index, gap in enumerate(gaps) if gap != SPACING]
    check(gaps and not wrong,
          "captured frames between clicks: all %d gaps are %d, so no frame was lost or repeated"
          % (len(gaps), SPACING) if not wrong else
          "captured frames between clicks: %d of %d gaps are not %d" % (len(wrong), len(gaps), SPACING))
    for index, gap in wrong[:10]:
        print("        after click %d: %d frames (%+d, %+.2f ms)"
              % (index, gap, gap - SPACING, (gap - SPACING) * 1000 / RATE))

    counters = re.findall(r"^.*frames_dropped=.*$", bridge, re.M)
    if counters:
        last = counters[-1]
        fields = dict(re.findall(r"(\w+)=(\d+)", last))
        lost = {name: int(fields[name]) for name in ("overruns", "socket_frames_dropped") if name in fields}
        check(not any(lost.values()), "daemon counters at the end: %s"
              % " ".join("%s=%s" % item for item in sorted(fields.items())
                         if item[0] in ("frames_in", "frames_out", "frames_dropped",
                                        "overruns", "socket_frames_dropped")))

    if len(traces) == len(taps) and traces:
        # A click's frame sat in the kernel's buffer until the read that carried
        # it returned: the frames behind it in that read, at 48 per millisecond.
        waited = [(start + frames - 1 - frame) / (RATE / 1000) for _, frame, start, frames in traces]
        served = [(tap[0] - trace[0]) / 1e6 for trace, tap in zip(traces, taps)]
        print("latency on the phone, %d clicks:" % len(traces))
        line("wait in the kernel's capture buffer", waited)
        line("daemon: read returns -> client has it", served)
        line("total: USB arrival -> client has it", [a + b for a, b in zip(waited, served)])

    print("%d check%s failed" % (failed, "" if failed == 1 else "s") if failed else "all checks passed")
    return 1 if failed else 0


def main():
    arguments = sys.argv[1:]
    if len(arguments) == 2 and arguments[0] == "generate":
        return generate(int(arguments[1]))
    if len(arguments) == 4 and arguments[0] == "report":
        return report(arguments[1], arguments[2], int(arguments[3]))
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
