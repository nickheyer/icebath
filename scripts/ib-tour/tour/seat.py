"""Runs inside the machine as a terminal window would there: opens a terminal of the machine's own, hands the tour its other end, and
becomes the program on it. A terminal opened inside is one the programs of the machine can name and open themselves, as tty and ps do."""

import fcntl
import os
import socket
import struct
import sys
import termios


def main():
    link = socket.socket(fileno=int(sys.argv[1]))
    rows, cols, wide, high = (int(word) for word in sys.argv[2:6])
    master, slave = os.openpty()
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, wide, high))
    socket.send_fds(link, [b"terminal"], [master])
    os.close(master)
    link.close()
    # The terminal becomes the one the program and everything it starts is run from
    os.setsid()
    fcntl.ioctl(slave, termios.TIOCSCTTY, 0)
    for fd in (0, 1, 2):
        os.dup2(slave, fd)
    if slave > 2:
        os.close(slave)
    os.execvp(sys.argv[6], sys.argv[6:])


if __name__ == "__main__":
    main()
