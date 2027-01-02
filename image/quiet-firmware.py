#!/usr/bin/env python3
"""Takes the logo and the "BdsDxe: loading" lines out of the UEFI firmware for VMs.

Windows also shows the firmware's logo while it starts, so hiding it later would
not be enough. Messages about errors stay. Nothing in the file moves: the two
places are overwritten, and the compressed part is packed again and is never
longer than it was.

Use: quiet-firmware.py <OVMF_CODE.fd>...
"""
import lzma
import struct
import sys

LZMA_SECTION = bytes.fromhex("98584eee143959429d6edc7bd79403cf")
LINE = '%a: %a %s "%s" from %s\n'.encode("utf-16-le")
LOGO = bytes.fromhex("1401c1003a00")  # an image with a byte for each of its 193 x 58 points
PIXELS = 193 * 58
END = 1  # of the list of images, in front of the colors


def once(data, what, name):
    at = data.find(what)
    if at < 0 or data.find(what, at + 1) >= 0:
        raise SystemExit(f"{name} was not found exactly once. Has the firmware changed?")
    return at


def quiet(data):
    data = bytearray(data)
    at = once(data, LINE, "the message")
    data[at : at + 2] = b"\0\0"  # an empty text
    at = once(data, LOGO, "the logo") + len(LOGO) + PIXELS + END
    palettes, size = struct.unpack_from("<HH", data, at)
    if palettes != 1 or size % 3 or not 0 < size <= 768:
        raise SystemExit("the logo has no colors where they should be")
    data[at + 4 : at + 4 + size] = bytes(size)  # every color is black
    return bytes(data)


def patch(path):
    with open(path, "rb") as f:
        rom = bytearray(f.read())
    guid = rom.find(LZMA_SECTION)
    if guid < 4:
        raise SystemExit(f"{path}: no compressed part")
    size = int.from_bytes(rom[guid - 4 : guid - 1], "little")
    (offset,) = struct.unpack_from("<H", rom, guid + 16)
    start, end = guid - 4 + offset, guid - 4 + size
    packed = bytes(rom[start:end])
    plain = lzma.decompress(packed, lzma.FORMAT_ALONE)
    new = quiet(plain)
    props, dictionary = packed[0], struct.unpack_from("<I", packed, 1)[0]
    lc, lp, pb = props % 9, props // 9 % 5, props // 45
    out = lzma.compress(new, lzma.FORMAT_ALONE, filters=[{
        "id": lzma.FILTER_LZMA1, "preset": 9 | lzma.PRESET_EXTREME,
        "dict_size": dictionary, "lc": lc, "lp": lp, "pb": pb}])
    # The firmware wants to know the size in front, which Python leaves open.
    out = out[:5] + struct.pack("<Q", len(new)) + out[13:]
    if len(out) > len(packed):
        raise SystemExit(f"{path}: {len(out) - len(packed)} bytes too long")
    out += bytes(len(packed) - len(out))
    check = lzma.LZMADecompressor(lzma.FORMAT_ALONE)
    if check.decompress(out, len(new)) != new:
        raise SystemExit(f"{path}: the result is damaged")
    rom[start:end] = out
    with open(path, "wb") as f:
        f.write(rom)
    print(f"{path}: quiet")


for p in sys.argv[1:]:
    patch(p)
