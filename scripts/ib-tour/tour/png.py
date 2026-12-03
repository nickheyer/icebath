import struct
import zlib


def _chunk(kind, data):
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))


def encode(rgb, width, height):
    stride = width * 3
    rows = bytearray()
    for start in range(0, stride * height, stride):
        rows += b"\0"
        rows += rgb[start : start + stride]
    head = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    return b"\x89PNG\r\n\x1a\n" + _chunk(b"IHDR", head) + _chunk(b"IDAT", zlib.compress(bytes(rows), 9)) + _chunk(b"IEND", b"")


def decode(data):
    if data[:8] != b"\x89PNG\r\n\x1a\n":
        raise ValueError("png")
    at, packed, width, height = 8, [], 0, 0
    while at + 12 <= len(data):
        size, kind = struct.unpack(">I4s", data[at : at + 8])
        if kind == b"IHDR":
            width, height, depth, color = struct.unpack(">IIBB", data[at + 8 : at + 18])
            if (depth, color) != (8, 2):
                raise ValueError(depth, color)
        elif kind == b"IDAT":
            packed.append(data[at + 8 : at + 8 + size])
        at += 12 + size
    rows = zlib.decompress(b"".join(packed))
    stride = width * 3 + 1
    if not width or len(rows) != stride * height or any(rows[start] for start in range(0, len(rows), stride)):
        raise ValueError(width, height)
    return b"".join(rows[start + 1 : start + stride] for start in range(0, len(rows), stride)), width, height
