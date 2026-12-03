SHIFT, ALT, CTRL, SUPER = 1, 2, 4, 8
_MODS = {"shift": SHIFT, "alt": ALT, "ctrl": CTRL, "super": SUPER}

_LETTER = {"up": "A", "down": "B", "right": "C", "left": "D", "home": "H", "end": "F", "f1": "P", "f2": "Q", "f3": "R", "f4": "S"}
_TILDE = {"insert": 2, "delete": 3, "pgup": 5, "pgdown": 6, "f5": 15, "f6": 17, "f7": 18, "f8": 19, "f9": 20, "f10": 21, "f11": 23,
          "f12": 24}
_BYTE = {"enter": (b"\r", 13), "tab": (b"\t", 9), "esc": (b"\x1b", 27), "backspace": (b"\x7f", 127), "space": (b" ", 32)}


def parse(chord):
    mods, parts = 0, chord.split("+")
    if chord.endswith("+"):
        parts = parts[:-2] + ["+"]
    for part in parts[:-1]:
        if part not in _MODS:
            raise ValueError(chord)
        mods |= _MODS[part]
    key = parts[-1]
    if len(key) != 1 and key not in _LETTER and key not in _TILDE and key not in _BYTE:
        raise ValueError(chord)
    return mods, key


def encode(chord, kitty=False):
    mods, key = parse(chord)
    if key in _LETTER:
        if mods:
            return f"\x1b[1;{mods + 1}{_LETTER[key]}".encode()
        return (("\x1bO" if key.startswith("f") else "\x1b[") + _LETTER[key]).encode()
    if key in _TILDE:
        return (f"\x1b[{_TILDE[key]};{mods + 1}~" if mods else f"\x1b[{_TILDE[key]}~").encode()
    if kitty:
        return _kitty(mods, key)
    return _plain(chord, mods, key)


def _kitty(mods, key):
    if key in _BYTE:
        plain, code = _BYTE[key]
        if not mods and key != "esc":
            return plain
        return f"\x1b[{code};{mods + 1}u".encode() if mods else f"\x1b[{code}u".encode()
    if not mods & ~SHIFT:
        return (key.upper() if mods & SHIFT else key).encode()
    return f"\x1b[{ord(key.lower())};{mods + 1}u".encode()


def _plain(chord, mods, key):
    if key in _BYTE:
        plain, _ = _BYTE[key]
        if key == "tab" and mods & SHIFT:
            plain = b"\x1b[Z"
        elif key == "space" and mods & CTRL:
            plain = b"\0"
        elif key == "backspace" and mods & CTRL:
            plain = b"\x08"
        elif mods & ~ALT and key in ("enter", "esc"):
            raise ValueError(chord)
        return (b"\x1b" if mods & ALT else b"") + plain
    sent = key.upper() if mods & SHIFT and key.isalpha() else key
    if mods & CTRL:
        if mods & SHIFT or not ("@" <= sent.upper() <= "_"):
            raise ValueError(chord)
        sent = chr(ord(sent.upper()) & 0x1F)
    return (b"\x1b" if mods & ALT else b"") + sent.encode()


def mouse(button, column, row, pressed=True, motion=False, mods=0):
    code = button + (32 if motion else 0) + (4 if mods & SHIFT else 0) + (8 if mods & ALT else 0) + (16 if mods & CTRL else 0)
    return f"\x1b[<{code};{column};{row}{'M' if pressed else 'm'}".encode()
