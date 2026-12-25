"""Builds emoji/list.json, the list the emoji picker shows, from Unicode's emoji-test.txt.

    python emoji/make_list.py path/to/emoji-test.txt

Get the file from https://www.unicode.org/Public/emoji/latest/emoji-test.txt.
Kept: fully-qualified emoji up to MAX_VERSION, without the skin-tone variants and
without keycaps. An entry is [emoji, name] or [emoji, name, version] when it is new
enough that an older Mac may not have a picture for it (the window checks those).
"""
import json, re, sys

MAX_VERSION = 15.1
CHECK_FROM = 13.0
TABS = [
    ("Smileys & People", ["Smileys & Emotion", "People & Body"]),
    ("Animals & Nature", ["Animals & Nature"]),
    ("Food & Drink", ["Food & Drink"]),
    ("Activities", ["Activities"]),
    ("Travel & Places", ["Travel & Places"]),
    ("Objects", ["Objects"]),
    ("Symbols", ["Symbols"]),
    ("Flags", ["Flags"]),
]

groups, group = {}, None
line_re = re.compile(r"^([0-9A-F ]+?)\s*;\s*fully-qualified\s*#\s*(\S+)\s+E(\d+\.\d+)\s+(.+)$")
for line in open(sys.argv[1], encoding="utf-8"):
    line = line.rstrip("\n")
    if line.startswith("# group:"):
        group = line.split(":", 1)[1].strip()
        continue
    m = line_re.match(line)
    if not m or group is None:
        continue
    cps = [int(c, 16) for c in m.group(1).split()]
    ver = float(m.group(3))
    if ver > MAX_VERSION or any(0x1F3FB <= c <= 0x1F3FF for c in cps) or cps[0] < 0x80:
        continue
    entry = ["".join(map(chr, cps)), m.group(4)]
    if ver >= CHECK_FROM:
        entry.append(ver)
    groups.setdefault(group, []).append(entry)

out = [{"n": name, "e": [e for g in parts for e in groups.get(g, [])]} for name, parts in TABS]
with open("emoji/list.json", "w", encoding="utf-8", newline="\n") as f:
    json.dump(out, f, ensure_ascii=False, separators=(",", ":"))
    f.write("\n")
print({t["n"]: len(t["e"]) for t in out}, sum(len(t["e"]) for t in out))
