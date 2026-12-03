import os
import socket
import struct

COOKIE = "MIT-MAGIC-COOKIE-1"


def write_authority(path, cookie):
    name = COOKIE.encode()
    entry = struct.pack(">H", 0xFFFF) + struct.pack(">H", 0) + struct.pack(">H", 0)
    entry += struct.pack(">H", len(name)) + name + struct.pack(">H", len(cookie)) + cookie
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "wb") as out:
        out.write(entry)


def _pad(data):
    return data + b"\0" * (-len(data) % 4)


class Display:
    def __init__(self, number, cookie):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.connect(f"/tmp/.X11-unix/X{number}")
        name = COOKIE.encode()
        self.sock.sendall(struct.pack("<BxHHHH2x", 0x6C, 11, 0, len(name), len(cookie)) + _pad(name) + _pad(cookie))
        head = self._read(8)
        status, _, _, _, extra = struct.unpack("<BBHHH", head)
        body = self._read(extra * 4)
        if status != 1:
            raise RuntimeError(body[: head[1]].decode("latin-1", "replace"))
        vendor_length, _, _, formats = struct.unpack_from("<HHBB", body, 16)
        screen = 32 + len(_pad(b"x" * vendor_length)) + formats * 8
        self.root = struct.unpack_from("<I", body, screen)[0]

    def _read(self, size):
        data = b""
        while len(data) < size:
            chunk = self.sock.recv(size - len(data))
            if not chunk:
                raise RuntimeError(size)
            data += chunk
        return data

    def _reply(self):
        while True:
            packet = self._read(32)
            if packet[0] == 1:
                return packet + self._read(struct.unpack_from("<I", packet, 4)[0] * 4)
            if packet[0] == 0:
                raise RuntimeError(packet[1])

    def children(self, window):
        self.sock.sendall(struct.pack("<BxHI", 15, 2, window))
        reply = self._reply()
        count = struct.unpack_from("<H", reply, 16)[0]
        return list(struct.unpack_from(f"<{count}I", reply, 32))

    def geometry(self, window):
        self.sock.sendall(struct.pack("<BxHI", 14, 2, window))
        reply = self._reply()
        return struct.unpack_from("<HH", reply, 16)

    def viewable(self, window):
        self.sock.sendall(struct.pack("<BxHI", 3, 2, window))
        reply = self._reply()
        return reply[26] == 2

    def focus(self, window):
        self.sock.sendall(struct.pack("<BBHII", 42, 1, 3, window, 0))
        self.geometry(self.root)

    def resize(self, window, width, height):
        self.sock.sendall(struct.pack("<BxHIH2xIIII", 12, 7, window, 1 | 2 | 4 | 8, 0, 0, width, height))
        self.geometry(self.root)

    def largest(self):
        best, area = None, 0
        for window in self.children(self.root):
            if not self.viewable(window):
                continue
            width, height = self.geometry(window)
            if width * height > area:
                best, area = window, width * height
        return best

    def close(self):
        self.sock.close()


def focus_largest(number, cookie):
    display = Display(number, cookie)
    try:
        best = display.largest()
        if best is None:
            return False
        display.focus(best)
        return True
    finally:
        display.close()


def resize_largest(number, cookie, width, height):
    display = Display(number, cookie)
    try:
        best = display.largest()
        if best is not None:
            display.resize(best, width, height)
    finally:
        display.close()
