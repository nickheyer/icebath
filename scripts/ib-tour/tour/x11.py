"""The little of the X protocol the tour speaks itself: the cookie file an X server and its clients share, and giving a window the keyboard
focus, which no window manager is there to do on the tour's own display."""

import os
import socket
import struct

COOKIE = "MIT-MAGIC-COOKIE-1"


def write_authority(path, cookie):
    """Writes an X authority file holding the cookie for every display of every host, which the server started with it takes and the
    clients pointed at it send."""
    name = COOKIE.encode()
    # Family, then address, display number, protocol name and data, each with its length before it: the wildcard family with no address
    # and no number stands for any display
    entry = struct.pack(">H", 0xFFFF) + struct.pack(">H", 0) + struct.pack(">H", 0)
    entry += struct.pack(">H", len(name)) + name + struct.pack(">H", len(cookie)) + cookie
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "wb") as out:
        out.write(entry)


def _pad(data):
    return data + b"\0" * (-len(data) % 4)


class Display:
    """One connection to an X server over its socket, kept just long enough to ask it something."""

    def __init__(self, number, cookie):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.connect(f"/tmp/.X11-unix/X{number}")
        name = COOKIE.encode()
        self.sock.sendall(struct.pack("<BxHHHH2x", 0x6C, 11, 0, len(name), len(cookie)) + _pad(name) + _pad(cookie))
        head = self._read(8)
        status, _, _, _, extra = struct.unpack("<BBHHH", head)
        body = self._read(extra * 4)
        if status != 1:
            raise RuntimeError("The X server refused the connection: " + body[: head[1]].decode("latin-1", "replace"))
        vendor_length, _, _, formats = struct.unpack_from("<HHBB", body, 16)
        screen = 32 + len(_pad(b"x" * vendor_length)) + formats * 8
        self.root = struct.unpack_from("<I", body, screen)[0]

    def _read(self, size):
        data = b""
        while len(data) < size:
            chunk = self.sock.recv(size - len(data))
            if not chunk:
                raise RuntimeError("The X server closed the connection.")
            data += chunk
        return data

    def _reply(self):
        """The next reply of the server, the events and errors before it passed over."""
        while True:
            packet = self._read(32)
            if packet[0] == 1:
                return packet + self._read(struct.unpack_from("<I", packet, 4)[0] * 4)
            if packet[0] == 0:
                raise RuntimeError(f"The X server answered a request with error {packet[1]}.")

    def children(self, window):
        """Windows directly inside the window, the lowest first."""
        self.sock.sendall(struct.pack("<BxHI", 15, 2, window))
        reply = self._reply()
        count = struct.unpack_from("<H", reply, 16)[0]
        return list(struct.unpack_from(f"<{count}I", reply, 32))

    def geometry(self, window):
        """Width and height of the window."""
        self.sock.sendall(struct.pack("<BxHI", 14, 2, window))
        reply = self._reply()
        return struct.unpack_from("<HH", reply, 16)

    def viewable(self, window):
        """Whether the window is shown on the screen."""
        self.sock.sendall(struct.pack("<BxHI", 3, 2, window))
        reply = self._reply()
        return reply[26] == 2

    def focus(self, window):
        """Gives the window the keyboard, as a window manager does for the window in front. The server is asked something after, so the
        request is known to have reached it by the time this returns."""
        self.sock.sendall(struct.pack("<BBHII", 42, 1, 3, window, 0))
        self.geometry(self.root)

    def resize(self, window, width, height):
        """Puts the window at the top left of the display at the size given, as a window manager would. The server is asked something
        after, so the request is known to have reached it by the time this returns."""
        self.sock.sendall(struct.pack("<BxHIH2xIIII", 12, 7, window, 1 | 2 | 4 | 8, 0, 0, width, height))
        self.geometry(self.root)

    def largest(self):
        """The largest window shown on the display, the terminal on a display that shows nothing else. None when none is shown."""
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
    """Gives the keyboard to the largest window shown on the display; whether there was one."""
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
    """Gives the largest window shown on the display the size given, at the top left of the display."""
    display = Display(number, cookie)
    try:
        best = display.largest()
        if best is not None:
            display.resize(best, width, height)
    finally:
        display.close()
