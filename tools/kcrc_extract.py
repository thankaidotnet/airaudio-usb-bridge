#!/usr/bin/env python3
"""Recover Module.symvers from a boot image, without building the kernel.

An out-of-tree module must carry the same CRC as the kernel for every symbol
it imports (CONFIG_MODVERSIONS). The CRCs normally come from a full kernel
build. They are also stored in the kernel image itself, in __kcrctab, next to
the export tables. This reads them from there.

  kcrc_extract.py boot.img Module.symvers

Written for arm64 Linux 4.14: 16-byte export entries (address, name pointer)
and 32-bit absolute CRCs. It refuses to write a file if the tables it finds
do not line up exactly.
"""
import re
import struct
import sys
import zlib

ANCHOR = b"usb_function_register"
IDENT = re.compile(rb"[A-Za-z_][A-Za-z0-9_.$]*")


def kernel_image(boot: bytes) -> bytes:
    if boot[:8] != b"ANDROID!":
        return boot
    kernel_size, = struct.unpack_from("<I", boot, 8)
    page, = struct.unpack_from("<I", boot, 36)
    raw = boot[page:page + kernel_size]
    if raw[:2] == b"\x1f\x8b":
        # A device tree can follow the gzip stream, so stop at its end.
        return zlib.decompressobj(31).decompress(raw)
    return raw


def main() -> int:
    src, dst = sys.argv[1], sys.argv[2]
    img = kernel_image(open(src, "rb").read())
    if img[56:60] != b"ARMd":
        print("not an arm64 kernel image", file=sys.stderr)
        return 1
    text_offset, = struct.unpack_from("<Q", img, 8)
    print(f"image bytes={len(img)} text_offset={text_offset:#x}")

    at = img.find(b"\0" + ANCHOR + b"\0")
    if at < 0:
        print("anchor symbol name not found", file=sys.stderr)
        return 1
    name_off = at + 1

    # File offset 0 is _text. Find its link address by looking for a pointer
    # to the anchor's name. A relocatable kernel keeps such pointers in its
    # relocation table (offset, type, addend) and leaves the field itself
    # empty, so a hit is either the export entry or a relocation for it.
    relative = 0x403  # R_AARCH64_RELATIVE
    base = entry = None
    reloc = {}
    for candidate in (0xFFFFFF8008080000, 0xFFFFFF8008000000 + text_offset, 0xFFFF000008080000, 0xFFFF000010080000):
        hit = img.find(struct.pack("<Q", candidate + name_off))
        if hit < 0 or hit % 8:
            continue
        base = candidate
        if hit >= 16 and struct.unpack_from("<Q", img, hit - 8)[0] == relative:
            rela = hit - 16
            while rela >= 24 and struct.unpack_from("<Q", img, rela - 16)[0] == relative:
                rela -= 24
            while rela + 24 <= len(img) and struct.unpack_from("<Q", img, rela + 8)[0] == relative:
                where, _, addend = struct.unpack_from("<QQQ", img, rela)
                reloc[where - base] = addend
                rela += 24
            entry = struct.unpack_from("<Q", img, hit - 16)[0] - base - 8
            print(f"relocation table: {len(reloc)} relative entries")
        else:
            entry = hit - 8
        break
    if base is None:
        print("no pointer to the anchor name found", file=sys.stderr)
        return 1
    print(f"link address of _text={base:#x}; anchor entry at file offset {entry:#x}")

    lo, hi = base, base + len(img)

    def word(off):
        return reloc[off] if off in reloc else struct.unpack_from("<Q", img, off)[0]

    def read(off):
        return word(off), word(off + 8)

    def valid(off):
        if off < 0 or off + 16 > len(img):
            return False
        # Only the name is checked. Some exports have a value outside the
        # image or no relocation at all.
        name = read(off)[1]
        if not lo <= name < hi:
            return False
        s = name - base
        end = img.find(b"\0", s, s + 128)
        return end > s and IDENT.fullmatch(img, s, end) is not None

    first = entry
    while valid(first - 16):
        first -= 16
    last = entry
    while valid(last + 16):
        last += 16
    count = (last - first) // 16 + 1

    def name_at(off):
        s = read(off)[1] - base
        return img[s:img.index(b"\0", s)].decode()

    names = [name_at(first + 16 * i) for i in range(count)]
    # Each export table is sorted by name. A drop in order starts the next one.
    starts = [0] + [i for i in range(1, count) if names[i] < names[i - 1]]
    tables = [(s, e) for s, e in zip(starts, starts[1:] + [count])]
    print(f"export entries={count} tables={[e - s for s, e in tables]}")
    if not 1 <= len(tables) <= 5:
        print("unexpected number of export tables", file=sys.stderr)
        return 1

    crc_off = last + 16
    strings_off = min(read(first + 16 * i)[1] for i in range(count)) - base
    gap = strings_off - crc_off
    print(f"crc table at {crc_off:#x}, strings at {strings_off:#x}, gap={gap} bytes, need {4 * count}")
    if not 4 * count <= gap < 4 * count + 16:
        print("CRC table size does not match the export count; not writing", file=sys.stderr)
        return 1

    crcs = struct.unpack_from(f"<{count}I", img, crc_off)
    kinds = ["EXPORT_SYMBOL", "EXPORT_SYMBOL_GPL", "EXPORT_UNUSED_SYMBOL", "EXPORT_UNUSED_SYMBOL_GPL", "EXPORT_SYMBOL_GPL_FUTURE"]
    if len(tables) == 2:
        kinds = ["EXPORT_SYMBOL", "EXPORT_SYMBOL_GPL"]
    with open(dst, "w") as out:
        for kind, (s, e) in zip(kinds, tables):
            for i in range(s, e):
                out.write(f"0x{crcs[i]:08x}\t{names[i]}\tvmlinux\t{kind}\n")
    zero = sum(1 for c in crcs if c == 0)
    print(f"wrote {count} symbols to {dst}; zero CRCs={zero}")
    for want in ("module_layout", "usb_function_register", "g_audio_setup", "printk"):
        if want in names:
            print(f"  {want} = 0x{crcs[names.index(want)]:08x}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
