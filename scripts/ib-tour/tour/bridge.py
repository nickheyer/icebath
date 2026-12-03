import json
import os
import socket
import sys
import tty


def main():
    link = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    link.connect(sys.argv[1])
    tty.setraw(0)
    said = {name: os.environ.get(name, "") for name in ("DBUS_SESSION_BUS_ADDRESS", "KONSOLE_DBUS_SERVICE", "KONSOLE_DBUS_SESSION",
                                                        "KONSOLE_DBUS_WINDOW", "KONSOLE_VERSION")}
    socket.send_fds(link, [json.dumps(said).encode()], [0])
    while link.recv(4096):
        pass


if __name__ == "__main__":
    main()
