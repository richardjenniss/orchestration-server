#!/usr/bin/env python3
"""Makes layouts.json from the system's xkeyboard-config with libxkbcommon.

Run it again only to add a layout: python3 gen.py > layouts.json
A layout maps physical keys, by their name in web browsers, to what they type
alone, with Shift, with AltGr and with both. Combining characters stand for
dead keys. Linux has other AltGr characters than Windows, so those come from the
table below.
"""
import ctypes, json, unicodedata

LAYOUTS = [("us", "", "US English"), ("gb", "", "UK English"), ("de", "", "German"), ("ch", "", "Swiss German"), ("ch", "fr", "Swiss French"),
           ("fr", "", "French"), ("be", "", "Belgian"), ("es", "", "Spanish"), ("latam", "", "Spanish (Latin America)"), ("it", "", "Italian"),
           ("pt", "", "Portuguese"), ("br", "", "Portuguese (Brazil)"), ("dk", "", "Danish"), ("no", "", "Norwegian"), ("se", "", "Swedish and Finnish"),
           ("pl", "", "Polish")]
CODES = {41: "Backquote", 12: "Minus", 13: "Equal", 26: "BracketLeft", 27: "BracketRight", 43: "Backslash", 39: "Semicolon", 40: "Quote",
         51: "Comma", 52: "Period", 53: "Slash", 86: "IntlBackslash", 89: "IntlRo"}
CODES.update({2 + i: "Digit" + c for i, c in enumerate("1234567890")})
for start, row in ((16, "QWERTYUIOP"), (30, "ASDFGHJKL"), (44, "ZXCVBNM")):
    CODES.update({start + i: "Key" + c for i, c in enumerate(row)})
# What AltGr types on Windows. A pair is AltGr alone and AltGr with Shift.
NORDIC = {"Digit2": "@", "Digit3": "£", "Digit4": "$", "Digit5": "€", "Digit7": "{", "Digit8": "[", "Digit9": "]", "Digit0": "}", "KeyE": "€",
          "BracketRight": "\u0303"}
SWISS = {"Digit1": "¦", "Digit2": "@", "Digit3": "#", "Digit4": "°", "Digit5": "§", "Digit6": "¬", "Digit7": "|", "Digit8": "¢", "Minus": "\u0301",
         "Equal": "\u0303", "KeyE": "€", "BracketLeft": "[", "BracketRight": "]", "Quote": "{", "Backslash": "}", "IntlBackslash": "\\"}
ALTGR = {
    "gb": {"Digit4": "€"},
    "de": {"Digit2": "²", "Digit3": "³", "Digit7": "{", "Digit8": "[", "Digit9": "]", "Digit0": "}", "Minus": "\\", "KeyQ": "@", "KeyE": "€",
           "BracketRight": "~", "KeyM": "µ", "IntlBackslash": "|"},
    "ch": SWISS, "chfr": SWISS,
    "fr": {"Digit2": "\u0303", "Digit3": "#", "Digit4": "{", "Digit5": "[", "Digit6": "|", "Digit7": "\u0300", "Digit8": "\\", "Digit9": "^", "Digit0": "@",
           "Minus": "]", "Equal": "}", "KeyE": "€"},
    "be": {"Digit1": "|", "Digit2": "@", "Digit3": "#", "Digit6": "^", "Digit9": "{", "Digit0": "}", "BracketLeft": "[", "BracketRight": "]",
           "Quote": "\u0301", "Backslash": "\u0300", "Slash": "\u0303", "IntlBackslash": "\\", "KeyE": "€"},
    "es": {"Backquote": "\\", "Digit1": "|", "Digit2": "@", "Digit3": "#", "Digit4": "\u0303", "Digit5": "€", "Digit6": "¬", "BracketLeft": "[",
           "BracketRight": "]", "Quote": "{", "Backslash": "}", "KeyE": "€"},
    "latam": {"KeyQ": "@", "Minus": "\\", "BracketRight": "~", "Quote": "^", "Backslash": "`"},
    "it": {"KeyE": "€", "Semicolon": "@", "Quote": "#", "BracketLeft": "[{", "BracketRight": "]}"},
    "pt": {"Digit2": "@", "Digit3": "£", "Digit4": "§", "Digit7": "{", "Digit8": "[", "Digit9": "]", "Digit0": "}", "BracketLeft": "\u0308", "KeyE": "€"},
    "br": {"Digit1": "¹", "Digit2": "²", "Digit3": "³", "Digit4": "£", "Digit5": "¢", "Digit6": "¬", "IntlRo": "°"},
    "dk": {**NORDIC, "Equal": "|", "IntlBackslash": "\\", "KeyM": "µ"},
    "no": {**NORDIC, "Equal": "\u0301"},
    "se": {**NORDIC, "Minus": "\\", "IntlBackslash": "|", "KeyM": "µ"},
    "pl": {"KeyA": "ąĄ", "KeyC": "ćĆ", "KeyE": "ęĘ", "KeyL": "łŁ", "KeyN": "ńŃ", "KeyO": "óÓ", "KeyS": "śŚ", "KeyX": "źŹ", "KeyZ": "żŻ", "KeyU": "€"},
}
DEAD = {0xfe50: "\u0300", 0xfe51: "\u0301", 0xfe52: "\u0302", 0xfe53: "\u0303", 0xfe57: "\u0308", 0xfe5b: "\u0327"}
SPACING = {"\u0300": "`", "\u0301": "´", "\u0302": "^", "\u0303": "~", "\u0308": "¨"}

x = ctypes.CDLL("libxkbcommon.so.0")
P, C = ctypes.c_void_p, ctypes.c_char_p
x.xkb_context_new.restype = x.xkb_keymap_new_from_names.restype = P
x.xkb_context_new.argtypes = [ctypes.c_int]


class Names(ctypes.Structure):
    _fields_ = [(n, C) for n in ("rules", "model", "layout", "variant", "options")]


x.xkb_keymap_new_from_names.argtypes = [P, ctypes.POINTER(Names), ctypes.c_int]
x.xkb_keymap_key_get_syms_by_level.argtypes = [P, ctypes.c_uint32, ctypes.c_uint32, ctypes.c_uint32, ctypes.POINTER(ctypes.POINTER(ctypes.c_uint32))]
x.xkb_keysym_to_utf32.argtypes = [ctypes.c_uint32]
x.xkb_keysym_to_utf32.restype = ctypes.c_uint32
ctx = x.xkb_context_new(0)
out = []
for layout, variant, name in LAYOUTS:
    model = b"abnt2" if layout == "br" else b"pc105"
    km = x.xkb_keymap_new_from_names(ctx, Names(b"evdev", model, layout.encode(), variant.encode(), b""), 0)
    assert km, layout
    keys = {}
    for code, dom in sorted(CODES.items()):
        if dom == "IntlRo" and layout != "br" or dom == "IntlBackslash" and layout == "us":
            continue
        levels = []
        for level in range(2):
            syms = ctypes.POINTER(ctypes.c_uint32)()
            n = x.xkb_keymap_key_get_syms_by_level(km, code + 8, 0, level, ctypes.byref(syms))
            c = ""
            if n == 1:
                u = x.xkb_keysym_to_utf32(syms[0])
                c = DEAD.get(syms[0]) or (chr(u) if u > 32 and u != 127 else "")
            levels.append(c)
        if layout == "fr" and dom == "Backquote":
            levels = ["²"]  # Windows has nothing with Shift there
        levels += ["", ""][len(levels) - 2:] if len(levels) < 2 else []
        levels += list(ALTGR.get(layout + variant, {}).get(dom, ""))
        while levels and not levels[-1]:
            levels.pop()
        if levels:
            keys[dom] = levels
    out.append({"id": layout + variant, "name": name, "keys": keys})
compose = {}
for mark, alone in SPACING.items():
    compose[alone] = [mark, " "]
for mark in DEAD.values():
    for c in "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ":
        n = unicodedata.normalize("NFC", c + mark)
        if len(n) == 1 and ord(n) < 256:
            compose[n] = [mark, c]
print(json.dumps({"layouts": out, "compose": compose}, ensure_ascii=False, separators=(",", ":")).replace('{"id"', '\n{"id"').replace('"compose"', '\n"compose"'))
