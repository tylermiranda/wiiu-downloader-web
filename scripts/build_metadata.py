#!/usr/bin/env python3
"""
Builds internal/catalog/metadata.json from GameTDB (wiiutdb.xml) and Metacritic
(games-data.csv), indexed by canonical 16-char uppercase Wii U Title ID.
"""
import csv
import io
import json
import os
import re
import sys
import urllib.request
import xml.etree.ElementTree as ET
import zipfile

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BUNDLED_DB = os.path.join(ROOT, "internal", "catalog", "bundled_db.txt")
OUT_JSON = os.path.join(ROOT, "internal", "catalog", "metadata.json")

GAMETDB_URL = "https://www.gametdb.com/wiiutdb.zip"
METACRITIC_URL = "https://raw.githubusercontent.com/hadiranadev/python-game-analytics/main/games-data.csv"

CTRL_LABELS = {
    "pad": "GamePad",
    "procontroller": "Pro Controller",
    "wiimote": "Wii Remote",
    "nunchuk": "Nunchuk",
    "classiccontroller": "Classic Controller",
    "wheel": "Wii Wheel",
    "balanceboard": "Balance Board",
    "zapper": "Wii Zapper",
    "microphone": "Microphone",
    "amiibo": "amiibo",
}

def norm_title(s: str) -> str:
    s = s.lower()
    # Strip trailing parenthetical region/language or Japanese dual titles
    s = re.sub(r'\s*\([^)]*\)\s*', ' ', s)
    s = re.sub(r'[™®©:\-\'’".,!?/&+]+', ' ', s)
    s = re.sub(r'\b(for wii u|wii u edition|wii u|deluxe edition)\b', ' ', s)
    s = re.sub(r'\s+', ' ', s).strip()
    return s

def norm_strict(s: str) -> str:
    s = s.lower()
    s = re.sub(r'[™®©:\-\'’".,!?/&+]+', ' ', s)
    s = re.sub(r'\s+', ' ', s).strip()
    return s

def region_pref(tdb_region: str, reg_mask: int) -> int:
    if (reg_mask & 2) and tdb_region == "NTSC-U":
        return 3
    if (reg_mask & 4) and tdb_region == "PAL":
        return 3
    if (reg_mask & 1) and tdb_region == "NTSC-J":
        return 3
    if tdb_region == "NTSC-U":
        return 2
    if tdb_region == "PAL":
        return 1
    return 0

def parse_bundled_titles():
    raw = open(BUNDLED_DB, "r", encoding="utf-8").read()
    pattern = re.compile(
        r'\{Name:"((?:[^"\\]|\\.)*)",TitleID:0x([0-9A-Fa-f]+),Region:(\d+),Key:\d+,Category:(\d+)\}'
    )
    items = []
    for m in pattern.finditer(raw):
        name = bytes(m.group(1), "utf-8").decode("unicode_escape")
        tid = int(m.group(2), 16)
        tid_hex = f"{tid:016X}"
        reg = int(m.group(3))
        cat = int(m.group(4))
        if cat == 5:  # skip disc-only
            continue
        items.append((tid_hex, name, reg, cat))
    return items

def load_gametdb():
    print("Fetching GameTDB wiiutdb.zip...")
    req = urllib.request.Request(GAMETDB_URL, headers={"User-Agent": "Mozilla/5.0"})
    data = urllib.request.urlopen(req, timeout=30).read()
    zf = zipfile.ZipFile(io.BytesIO(data))
    root = ET.fromstring(zf.read(zf.namelist()[0]))

    by_norm = {}
    for g in root.findall("game"):
        gid = (g.findtext("id") or "").strip()
        region = (g.findtext("region") or "").strip()
        loc_en = g.find("locale[@lang='EN']")
        title = (loc_en.findtext("title") if loc_en is not None else "") or g.attrib.get("name", "")
        synopsis = (loc_en.findtext("synopsis") if loc_en is not None else "") or ""
        synopsis = re.sub(r'\s+', ' ', synopsis).strip()
        if len(synopsis) > 420:
            synopsis = synopsis[:417].rstrip() + "..."

        date_el = g.find("date")
        release_date = ""
        if date_el is not None and date_el.attrib.get("year"):
            y = date_el.attrib.get("year", "").strip()
            mo = (date_el.attrib.get("month") or "01").strip().zfill(2)
            dy = (date_el.attrib.get("day") or "01").strip().zfill(2)
            if y.isdigit() and len(y) == 4:
                if not mo.isdigit() or int(mo) < 1 or int(mo) > 12:
                    mo = "01"
                if not dy.isdigit() or int(dy) < 1 or int(dy) > 31:
                    dy = "01"
                release_date = f"{y}-{mo}-{dy}"

        inp = g.find("input")
        local_players = 0
        controllers = []
        if inp is not None:
            try:
                local_players = int(inp.attrib.get("players", "0") or 0)
            except ValueError:
                local_players = 0
            seen_c = set()
            for ctrl in inp.findall("control"):
                ctype = (ctrl.attrib.get("type") or "").lower()
                label = CTRL_LABELS.get(ctype)
                if label and label not in seen_c:
                    seen_c.add(label)
                    controllers.append(label)

        wifi = g.find("wi-fi")
        online_players = 0
        if wifi is not None:
            try:
                online_players = int(wifi.attrib.get("players", "0") or 0)
            except ValueError:
                online_players = 0

        rating_el = g.find("rating")
        esrb = ""
        if rating_el is not None and rating_el.attrib.get("value"):
            esrb = rating_el.attrib.get("value", "").strip()

        genre_raw = (g.findtext("genre") or "").strip()
        genre = ", ".join(p.strip().title() for p in genre_raw.split(",") if p.strip())[:60]

        rec = {
            "gametdb_id": gid,
            "region": region,
            "release_date": release_date,
            "local_players": local_players,
            "online_players": online_players,
            "genre": genre,
            "developer": (g.findtext("developer") or "").strip(),
            "publisher": (g.findtext("publisher") or "").strip(),
            "esrb": esrb,
            "controllers": controllers,
            "synopsis": synopsis,
        }

        for k in {norm_strict(title), norm_title(title)}:
            if not k:
                continue
            by_norm.setdefault(k, []).append(rec)

    print(f"Parsed {len(root.findall('game'))} GameTDB records ({len(by_norm)} normalized keys).")
    return by_norm

def parse_mc_date(raw: str) -> str:
    months = {
        "january": "01", "february": "02", "march": "03", "april": "04",
        "may": "05", "june": "06", "july": "07", "august": "08",
        "september": "09", "october": "10", "november": "11", "december": "12",
    }
    m = re.match(r'([A-Za-z]+)\s+(\d{1,2}),\s*(\d{4})', (raw or "").strip())
    if not m:
        return ""
    mo = months.get(m.group(1).lower())
    if not mo:
        return ""
    return f"{m.group(3)}-{mo}-{int(m.group(2)):02d}"

def load_metacritic():
    print("Fetching Metacritic games-data.csv...")
    raw = urllib.request.urlopen(METACRITIC_URL, timeout=25).read().decode("utf-8", errors="replace")
    wiiu_map = {}
    nintendo_map = {}
    other_map = {}

    plat_nice = {
        "wiiu": "Wii U",
        "wii": "Wii",
        "nintendo64": "N64",
        "gameboyadvance": "GBA",
        "ds": "DS",
        "gamecube": "GameCube",
        "3ds": "3DS",
        "switch": "Switch",
    }

    for r in csv.DictReader(io.StringIO(raw)):
        name = (r.get("name") or "").strip()
        sc_raw = (r.get("score") or "").strip()
        if not name or not sc_raw.isdigit():
            continue
        score = int(sc_raw)
        if score <= 0 or score > 100:
            continue
        us_raw = (r.get("user score") or "").strip()
        try:
            user_score = round(float(us_raw), 1)
        except ValueError:
            user_score = 0.0
        plat_key = re.sub(r'[^a-z0-9]', '', (r.get("platform") or "").lower())
        rdate = parse_mc_date(r.get("r-date", ""))
        rec = {
            "rating": score,
            "user_score": user_score,
            "rating_source": plat_nice.get(plat_key, (r.get("platform") or "").strip()),
            "mc_date": rdate,
        }
        keys = {norm_strict(name), norm_title(name)}
        for k in keys:
            if not k:
                continue
            if plat_key == "wiiu":
                wiiu_map[k] = rec
            elif plat_key in ("wii", "nintendo64", "gameboyadvance", "ds", "gamecube"):
                if k not in nintendo_map or score > nintendo_map[k]["rating"]:
                    nintendo_map[k] = rec
            else:
                if k not in other_map or score > other_map[k]["rating"]:
                    other_map[k] = rec

    print(f"Parsed Metacritic: wiiu={len(wiiu_map)}, nintendo_vc={len(nintendo_map)}, other={len(other_map)}")
    return wiiu_map, nintendo_map, other_map

def main():
    titles = parse_bundled_titles()
    tdb = load_gametdb()
    mc_wiiu, mc_nintendo, mc_other = load_metacritic()

    out = {}
    stats = {"total": len(titles), "matched": 0, "dates": 0, "ratings": 0, "multiplayer": 0}

    for tid_hex, name, reg_mask, cat in titles:
        # Primarily match base games & demos; updates/DLC inherit parent info cleanly if exact name matches
        candidates = []
        for k in (norm_strict(name), norm_title(name)):
            if k in tdb:
                candidates = tdb[k]
                break

        best_tdb = None
        if candidates:
            best_tdb = max(candidates, key=lambda r: (region_pref(r["region"], reg_mask), bool(r["synopsis"]), bool(r["release_date"])))

        mc = None
        for k in (norm_strict(name), norm_title(name)):
            if k in mc_wiiu:
                mc = mc_wiiu[k]
                break
        if mc is None:
            for k in (norm_strict(name), norm_title(name)):
                if k in mc_nintendo:
                    mc = mc_nintendo[k]
                    break
        if mc is None and cat == 0:
            for k in (norm_strict(name), norm_title(name)):
                if k in mc_other:
                    mc = mc_other[k]
                    break

        if best_tdb is None and mc is None:
            continue

        entry = {}
        if best_tdb:
            if best_tdb["gametdb_id"]:
                entry["gametdb_id"] = best_tdb["gametdb_id"]
            if best_tdb["release_date"]:
                entry["release_date"] = best_tdb["release_date"]
            if best_tdb["local_players"] > 0:
                entry["local_players"] = best_tdb["local_players"]
            if best_tdb["online_players"] > 0:
                entry["online_players"] = best_tdb["online_players"]
            if best_tdb["genre"]:
                entry["genre"] = best_tdb["genre"]
            if best_tdb["developer"]:
                entry["developer"] = best_tdb["developer"]
            if best_tdb["publisher"]:
                entry["publisher"] = best_tdb["publisher"]
            if best_tdb["esrb"]:
                entry["esrb"] = best_tdb["esrb"]
            if best_tdb["controllers"]:
                entry["controllers"] = best_tdb["controllers"]
            if best_tdb["synopsis"]:
                entry["synopsis"] = best_tdb["synopsis"]

        if mc:
            entry["rating"] = mc["rating"]
            if mc["user_score"] > 0:
                entry["user_score"] = mc["user_score"]
            if mc["rating_source"]:
                entry["rating_source"] = mc["rating_source"]
            if not entry.get("release_date") and mc["mc_date"] and mc["rating_source"] == "Wii U":
                entry["release_date"] = mc["mc_date"]

        if not entry:
            continue

        out[tid_hex] = entry
        stats["matched"] += 1
        if entry.get("release_date"):
            stats["dates"] += 1
        if entry.get("rating"):
            stats["ratings"] += 1
        if entry.get("local_players", 0) > 1 or entry.get("online_players", 0) > 1:
            stats["multiplayer"] += 1

    os.makedirs(os.path.dirname(OUT_JSON), exist_ok=True)
    with open(OUT_JSON, "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, separators=(",", ":"))

    size_kb = os.path.getsize(OUT_JSON) / 1024.0
    print(f"Wrote {OUT_JSON} ({size_kb:.1f} KB): {stats}")

if __name__ == "__main__":
    main()
