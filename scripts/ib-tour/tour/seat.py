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
    os.setsid()
    fcntl.ioctl(slave, termios.TIOCSCTTY, 0)
    for fd in (0, 1, 2):
        os.dup2(slave, fd)
    if slave > 2:
        os.close(slave)
    os.execvp(sys.argv[6], sys.argv[6:])


if __name__ == "__main__":
    main()
