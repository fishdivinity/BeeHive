#!/usr/bin/env python3
"""Independent WinZip AES / ZIP64 oracle for Go backup zip tests.

Implemented from the WinZip AES specification using only Python stdlib plus
pycryptodome (AES-ECB) — deliberately shares no code with internal/backup.

Usage:
  python zip_oracle.py verify <zip> <password> <src_dir>
  python zip_oracle.py gen-fixtures <outdir>

`verify` extracts the archive independently and compares every regular file
under src_dir byte-for-byte (UTF-8 filenames, empty files, nested dirs, AE-1/AE-2,
plain stored/deflate, ZIP64).

`gen-fixtures` writes small independent fixtures + manifest.json consumed by
zip_oracle_test.go; regenerate them only when the fixture set changes.
Exit code 77 means pycryptodome is unavailable (tests skip).
"""
import base64
import hashlib
import hmac
import json
import os
import struct
import sys
import zlib


def die(msg, code=1):
    print(msg, file=sys.stderr)
    return code


try:
    from Crypto.Cipher import AES
except Exception:
    print("SKIP: pycryptodome is not installed", file=sys.stderr)
    sys.exit(77)

EOCD_SIG = 0x06054B50
Z64_LOC_SIG = 0x07064B50
Z64_EOCD_SIG = 0x06064B50
CD_SIG = 0x02014B50
LOCAL_SIG = 0x04034B50
AE_EXTRA_ID = 0x9901
ZIP64_EXTRA_ID = 0x0001
AES_STRENGTH = {1: (16, 8), 2: (24, 12), 3: (32, 16)}
DOS_TIME = (5 << 11) | (6 << 5) | (7 // 2)  # 05:06:07
DOS_DATE = ((2026 - 1980) << 9) | (3 << 5) | 4  # 2026-03-04


def raw_deflate(data):
    co = zlib.compressobj(6, zlib.DEFLATED, -15)
    return co.compress(data) + co.flush()


def winzip_ctr(key, data):
    cipher = AES.new(key, AES.MODE_ECB)
    out = bytearray(len(data))
    counter = 1
    pos = 0
    while pos < len(data):
        ks = cipher.encrypt(counter.to_bytes(16, "little"))
        n = min(16, len(data) - pos)
        for i in range(n):
            out[pos + i] = data[pos + i] ^ ks[i]
        pos += n
        counter += 1
    return bytes(out)


def derive_keys(password, salt, key_len):
    return hashlib.pbkdf2_hmac(
        "sha1", password.encode("utf-8"), salt, 1000, dklen=2 * key_len + 2
    )


def aes_extra(ae_version, strength, method):
    return struct.pack("<HHH2sBH", AE_EXTRA_ID, 7, ae_version, b"AE", strength, method)


def zip64_extra(values):
    # values in fixed order: uncompressed, compressed, offset, disk
    body = b"".join(values)
    return struct.pack("<HH", ZIP64_EXTRA_ID, len(body)) + body


class EntrySpec:
    def __init__(
        self,
        name,
        data,
        *,
        aes=True,
        password="pw-oracle",
        ae_version=2,
        strength=3,
        method=8,
        force_zip64=False,
        declared_crc=None,
        declared_uncompressed=None,
        declared_compressed_delta=0,
        zipcrypto=False,
    ):
        self.name = name
        self.data = data
        self.aes = aes
        self.password = password
        self.ae_version = ae_version
        self.strength = strength
        self.method = method  # 0 store / 8 deflate (actual data method)
        self.force_zip64 = force_zip64
        self.declared_crc = declared_crc
        self.declared_uncompressed = declared_uncompressed
        self.declared_compressed_delta = declared_compressed_delta
        self.zipcrypto = zipcrypto


def build_zip(entries, *, force_eocd_zip64=False):
    out = bytearray()
    central = []
    counter = 0
    for e in entries:
        counter += 1
        name_b = e.name.encode("utf-8")
        utf8 = not e.name.isascii()
        flags = (0x800 if utf8 else 0)
        if e.zipcrypto:
            flags |= 0x1
        comp = raw_deflate(e.data) if e.method == 8 else e.data
        stored_crc = zlib.crc32(e.data) & 0xFFFFFFFF
        if e.aes:
            key_len, salt_len = AES_STRENGTH[e.strength]
            salt = hashlib.sha256(f"salt:{e.name}:{counter}".encode()).digest()[:salt_len]
            keys = derive_keys(e.password, salt, key_len)
            enc_key, mac_key, verify = keys[:key_len], keys[key_len:2 * key_len], keys[2 * key_len:2 * key_len + 2]
            ct = winzip_ctr(enc_key, comp)
            mac = hmac.new(mac_key, ct, hashlib.sha1).digest()[:10]
            payload = salt + verify + ct + mac
            flags |= 0x1
            method_field = 99
            crc = 0 if e.ae_version == 2 else stored_crc
            if e.ae_version == 2 and e.declared_crc is not None:
                crc = e.declared_crc
            if e.ae_version == 1 and e.declared_crc is not None:
                crc = e.declared_crc
            ae = aes_extra(e.ae_version, e.strength, e.method)
        elif e.zipcrypto:
            # Traditional ZipCrypto flag set on a non-AES entry (payload is opaque bytes).
            payload = b"ZIPC" + b"\x00" * 20
            method_field = 8
            crc = stored_crc
            ae = b""
        else:
            payload = comp
            method_field = e.method
            crc = stored_crc if e.declared_crc is None else e.declared_crc
            ae = b""
        raw_uncomp = len(e.data) if e.declared_uncompressed is None else e.declared_uncompressed
        raw_comp = len(payload) + e.declared_compressed_delta
        offset = len(out)
        need_u = e.force_zip64 or raw_uncomp >= 0xFFFFFFFF
        need_c = e.force_zip64 or raw_comp >= 0xFFFFFFFF
        need_o = e.force_zip64 or offset >= 0xFFFFFFFF
        local_extra = ae
        if need_u or need_c:
            local_extra += zip64_extra([struct.pack("<Q", raw_uncomp), struct.pack("<Q", raw_comp)])
        local = struct.pack(
            "<IHHHHHIIIHH",
            LOCAL_SIG,
            51 if e.aes else 20,
            flags,
            method_field,
            DOS_TIME,
            DOS_DATE,
            crc,
            0xFFFFFFFF if need_c else raw_comp,
            0xFFFFFFFF if need_u else raw_uncomp,
            len(name_b),
            len(local_extra),
        )
        out += local + name_b + local_extra + payload
        central.append(
            (e, name_b, flags, method_field, crc, raw_uncomp, raw_comp, offset, need_u, need_c, need_o, ae)
        )

    cd_offset = len(out)
    for e, name_b, flags, method_field, crc, raw_uncomp, raw_comp, offset, need_u, need_c, need_o, ae in central:
        extra = ae
        body = b""
        if need_u:
            body += struct.pack("<Q", raw_uncomp)
        if need_c:
            body += struct.pack("<Q", raw_comp)
        if need_o:
            body += struct.pack("<Q", offset)
        if body:
            extra += zip64_extra_meta(body)
        cd = struct.pack(
            "<IHHHHHHIIIHHHHHII",
            CD_SIG,
            (3 << 8) | 20,
            51 if e.aes else 20,
            flags,
            method_field,
            DOS_TIME,
            DOS_DATE,
            crc,
            0xFFFFFFFF if need_c else raw_comp,
            0xFFFFFFFF if need_u else raw_uncomp,
            len(name_b),
            len(extra),
            0,
            0,
            0,
            0o100644 << 16,
            0xFFFFFFFF if need_o else offset,
        )
        out += cd + name_b + extra
    cd_size = len(out) - cd_offset
    count = len(entries)
    need_eocd64 = force_eocd_zip64 or count >= 0xFFFF or cd_size >= 0xFFFFFFFF or cd_offset >= 0xFFFFFFFF
    if need_eocd64:
        z64_offset = len(out)
        out += struct.pack(
            "<IQHHIIQQQQ",
            Z64_EOCD_SIG,
            44,
            45,
            45,
            0,
            0,
            count,
            count,
            cd_size,
            cd_offset,
        )
        out += struct.pack("<IIQI", Z64_LOC_SIG, 0, z64_offset, 1)
    count16 = 0xFFFF if (force_eocd_zip64 or count >= 0xFFFF) else count
    size32 = 0xFFFFFFFF if (force_eocd_zip64 or cd_size >= 0xFFFFFFFF) else cd_size
    off32 = 0xFFFFFFFF if (force_eocd_zip64 or cd_offset >= 0xFFFFFFFF) else cd_offset
    out += struct.pack("<IHHHHIIH", EOCD_SIG, 0, 0, count16, count16, size32, off32, 0)
    return bytes(out)


def zip64_extra_meta(body):
    return struct.pack("<HH", ZIP64_EXTRA_ID, len(body)) + body


def parse_extra(extra):
    out = {}
    pos = 0
    while pos + 4 <= len(extra):
        eid, size = struct.unpack_from("<HH", extra, pos)
        out[eid] = extra[pos + 4:pos + 4 + size]
        pos += 4 + size
    return out


def read_zip(data, password):
    """Independent extractor: returns ({name: bytes}, stats dict)."""
    if len(data) < 22:
        raise ValueError("no EOCD")
    start = max(0, len(data) - 22 - 0xFFFF)
    eocd_rel = -1
    for i in range(len(data) - 22, start - 1, -1):
        if struct.unpack_from("<I", data, i)[0] == EOCD_SIG:
            comment_len = struct.unpack_from("<H", data, i + 20)[0]
            if i + 22 + comment_len == len(data):
                eocd_rel = i
                break
    if eocd_rel < 0:
        raise ValueError("EOCD not found")
    disk, cd_disk, cdisk, ctotal, cdsize, cdoff = struct.unpack_from("<HHHHII", data, eocd_rel + 4)
    if disk != 0 or cd_disk != 0:
        raise ValueError("multi-volume")
    if cdisk == 0xFFFF or ctotal == 0xFFFF or cdsize == 0xFFFFFFFF or cdoff == 0xFFFFFFFF:
        loc = eocd_rel - 20
        if loc < 0 or struct.unpack_from("<I", data, loc)[0] != Z64_LOC_SIG:
            raise ValueError("ZIP64 locator missing")
        z64_disk, z64_off, total_disks = struct.unpack_from("<IQI", data, loc + 4)
        if z64_disk != 0 or total_disks != 1:
            raise ValueError("multi-volume")
        sig, recsize, made, needed, disk2, cd_disk2, cdisk, ctotal, cdsize, cdoff = struct.unpack_from(
            "<IQHHIIQQQQ", data, z64_off
        )
        if sig != Z64_EOCD_SIG or recsize < 44:
            raise ValueError("bad ZIP64 EOCD")
        if disk2 != 0 or cd_disk2 != 0:
            raise ValueError("multi-volume")
    if cdisk != ctotal:
        raise ValueError("multi-volume")
    pos = cdoff
    entries = {}
    stats = {"aes": 0, "plain": 0, "zip64_entries": 0}
    for _ in range(ctotal):
        if struct.unpack_from("<I", data, pos)[0] != CD_SIG:
            raise ValueError("bad CD")
        (
            made_by, needed, flags, method, dos_time, dos_date, crc, comp32, uncomp32,
            nlen, elen, clen, dstart, iattr, eattr, off32,
        ) = struct.unpack_from("<HHHHHHIIIHHHHHII", data, pos + 4)
        name = data[pos + 46:pos + 46 + nlen].decode("utf-8")
        extra = parse_extra(data[pos + 46 + nlen:pos + 46 + nlen + elen])
        pos += 46 + nlen + elen + clen
        comp = comp32
        uncomp = uncomp32
        off = off32
        check_disk = dstart
        if uncomp32 == 0xFFFFFFFF or comp32 == 0xFFFFFFFF or off32 == 0xFFFFFFFF or dstart == 0xFFFF:
            body = extra.get(ZIP64_EXTRA_ID)
            if body is None:
                raise ValueError("missing ZIP64 extra")
            bp = 0
            if uncomp32 == 0xFFFFFFFF:
                uncomp = struct.unpack_from("<Q", body, bp)[0]
                bp += 8
            if comp32 == 0xFFFFFFFF:
                comp = struct.unpack_from("<Q", body, bp)[0]
                bp += 8
            if off32 == 0xFFFFFFFF:
                off = struct.unpack_from("<Q", body, bp)[0]
                bp += 8
            if dstart == 0xFFFF:
                check_disk = struct.unpack_from("<I", body, bp)[0]
            stats["zip64_entries"] += 1
        if check_disk != 0:
            raise ValueError("multi-volume")
        # local header
        sig, lneeded, lflags, lmethod, ltime, ldate, lcrc, lcomp, luncomp, lnlen, lelen = struct.unpack_from(
            "<IHHHHHIIIHH", data, off
        )
        if sig != LOCAL_SIG:
            raise ValueError("bad local header")
        local_extra = parse_extra(data[off + 30 + lnlen:off + 30 + lnlen + lelen])
        dstart_off = off + 30 + lnlen + lelen
        payload = data[dstart_off:dstart_off + comp]
        if len(payload) != comp:
            raise ValueError("truncated payload")
        ae = parse_extra(extra.get(AE_EXTRA_ID, b""))
        if AE_EXTRA_ID in extra:
            ae_body = extra[AE_EXTRA_ID]
            ae_version, vendor, strength, actual_method = struct.unpack("<H2sBH", ae_body)
            if vendor != b"AE":
                raise ValueError("bad AES vendor")
            if flags & 0x1 == 0:
                raise ValueError("AES without encrypted flag")
            key_len, salt_len = AES_STRENGTH[strength]
            if len(payload) < salt_len + 2 + 10:
                raise ValueError("AES payload too short")
            salt = payload[:salt_len]
            verify = payload[salt_len:salt_len + 2]
            ct = payload[salt_len + 2:-10]
            mac_expected = payload[-10:]
            keys = derive_keys(password, salt, key_len)
            if verify != keys[2 * key_len:2 * key_len + 2]:
                raise ValueError("bad password")
            mac = hmac.new(keys[key_len:2 * key_len], ct, hashlib.sha1).digest()[:10]
            if not hmac.compare_digest(mac, mac_expected):
                raise ValueError("bad HMAC")
            comp_data = winzip_ctr(keys[:key_len], ct)
            if actual_method == 8:
                content = zlib.decompress(comp_data, -15)
            elif actual_method == 0:
                content = comp_data
            else:
                raise ValueError("unsupported AES method")
            if len(content) != uncomp:
                raise ValueError("size mismatch")
            if ae_version == 1:
                if (zlib.crc32(content) & 0xFFFFFFFF) != crc:
                    raise ValueError("CRC mismatch")
            stats["aes"] += 1
        else:
            if flags & 0x1:
                raise ValueError("non-AES encrypted entry")
            if method == 8:
                content = zlib.decompress(payload, -15)
            elif method == 0:
                content = payload
            else:
                raise ValueError("unsupported method")
            if len(content) != uncomp:
                raise ValueError("size mismatch")
            if (zlib.crc32(content) & 0xFFFFFFFF) != crc:
                raise ValueError("CRC mismatch")
            stats["plain"] += 1
        if name.endswith("/"):
            continue
        entries[name] = content
    return entries, stats


FIXTURE_FILES = {
    "a.txt": b"hello oracle\n",
    "empty.bin": b"",
    "nested/\u4e2d\u6587.txt": "中文内容 UTF-8\n".encode("utf-8"),
    "dir/sub/deep.bin": bytes((i * 37 + 11) % 256 for i in range(4096)),
    "dir/zeros.dat": b"\x00" * 8192,
}


def gen_fixtures(outdir):
    os.makedirs(outdir, exist_ok=True)
    manifest = {
        "oracle": "pycryptodome AES-ECB + stdlib hashlib/hmac/zlib/struct",
        "python": sys.version.split()[0],
        "fixtures": [],
    }

    def add(fname, data, password, files=None, should_fail=False, note=""):
        with open(os.path.join(outdir, fname), "wb") as fh:
            fh.write(data)
        manifest["fixtures"].append(
            {
                "file": fname,
                "password": password,
                "should_fail": should_fail,
                "note": note,
                "files": {k: base64.b64encode(v).decode() for k, v in (files or {}).items()},
            }
        )

    pw = "oracle-pass-\u4e2d\u6587"
    aes2 = build_zip([EntrySpec(n, d, password=pw) for n, d in FIXTURE_FILES.items()])
    add("oracle_aes2_deflate.zip", aes2, pw, FIXTURE_FILES, note="AE-2 AES-256 deflate")
    aes2_store = build_zip([EntrySpec(n, d, password=pw, method=0) for n, d in FIXTURE_FILES.items()])
    add("oracle_aes2_store.zip", aes2_store, pw, FIXTURE_FILES, note="AE-2 AES-256 stored")
    aes1 = build_zip([EntrySpec(n, d, password=pw, ae_version=1, method=8) for n, d in FIXTURE_FILES.items()])
    add("oracle_aes1_deflate.zip", aes1, pw, FIXTURE_FILES, note="AE-1 CRC32 checked")
    aes64 = build_zip(
        [EntrySpec(n, d, password=pw, force_zip64=True) for n, d in FIXTURE_FILES.items()],
        force_eocd_zip64=True,
    )
    add("oracle_aes2_zip64.zip", aes64, pw, FIXTURE_FILES, note="ZIP64 extra + EOCD64 + locator")
    plain = build_zip([EntrySpec(n, d, aes=False, method=8) for n, d in FIXTURE_FILES.items()])
    add("oracle_plain_deflate.zip", plain, "", FIXTURE_FILES, note="plain deflate")
    plain_store = build_zip([EntrySpec(n, d, aes=False, method=0) for n, d in FIXTURE_FILES.items()])
    add("oracle_plain_store.zip", plain_store, "", FIXTURE_FILES, note="plain stored")
    plain64 = build_zip(
        [EntrySpec(n, d, aes=False, method=8, force_zip64=True) for n, d in FIXTURE_FILES.items()],
        force_eocd_zip64=True,
    )
    add("oracle_plain_zip64.zip", plain64, "", FIXTURE_FILES, note="plain ZIP64")

    # Historical Go archives wrote version needed = 20; reader must tolerate it.
    v20 = bytearray(aes2)
    # patch first local header version needed (offset 4) and first central header version needed
    struct.pack_into("<H", v20, 4, 20)
    cd_off = v20.find(struct.pack("<I", CD_SIG))
    if cd_off >= 0:
        struct.pack_into("<H", v20, cd_off + 6, 20)
    add("oracle_aes2_version20.zip", bytes(v20), pw, FIXTURE_FILES, note="historical version needed 20")

    # Negative fixtures.
    zipcrypto = build_zip([EntrySpec("secret.txt", b"hidden", aes=False, method=8, zipcrypto=True)])
    add("bad_zipcrypto.zip", zipcrypto, "pw", {}, should_fail=True, note="ZipCrypto flag rejected")
    bad_crc = build_zip(
        [EntrySpec("a.txt", b"crc broken", aes=False, method=8, declared_crc=0xDEADBEEF)]
    )
    add("bad_crc_plain.zip", bad_crc, "", {}, should_fail=True, note="plain CRC32 mismatch")
    bad_size_plain = build_zip(
        [EntrySpec("a.txt", b"size broken", aes=False, method=8, declared_uncompressed=999)]
    )
    add("bad_size_plain.zip", bad_size_plain, "", {}, should_fail=True, note="plain declared size mismatch")
    bad_size_aes = build_zip(
        [EntrySpec("a.txt", b"size broken aes", password=pw, declared_uncompressed=999)]
    )
    add("bad_size_aes.zip", bad_size_aes, pw, {}, should_fail=True, note="AES declared size mismatch")
    bad_crc_aes1 = build_zip(
        [EntrySpec("a.txt", b"crc broken aes1", password=pw, ae_version=1, declared_crc=0xDEADBEEF)]
    )
    add("bad_crc_aes1.zip", bad_crc_aes1, pw, {}, should_fail=True, note="AE-1 CRC32 mismatch")
    trunc_member = build_zip(
        [EntrySpec("a.txt", b"truncated member", password=pw, declared_compressed_delta=100000)]
    )
    add("bad_truncated_member.zip", trunc_member, pw, {}, should_fail=True, note="compressed size beyond EOF")
    trunc_tail = aes2[:-40]
    add("bad_truncated_tail.zip", trunc_tail, pw, {}, should_fail=True, note="EOCD truncated")
    mv = bytearray(plain)
    eocd = mv.rfind(struct.pack("<I", EOCD_SIG))
    struct.pack_into("<H", mv, eocd + 4, 1)
    struct.pack_into("<H", mv, eocd + 6, 1)
    add("bad_multi_volume.zip", bytes(mv), "", {}, should_fail=True, note="multi-volume EOCD rejected")
    mv64 = bytearray(plain64)
    loc = mv64.rfind(struct.pack("<I", Z64_LOC_SIG))
    struct.pack_into("<I", mv64, loc + 16, 2)
    add("bad_multi_volume_zip64.zip", bytes(mv64), "", {}, should_fail=True, note="multi-volume locator rejected")
    traversal = build_zip([EntrySpec("../evil.txt", b"evil", aes=False, method=8)])
    add("bad_traversal.zip", traversal, "", {}, should_fail=True, note="path traversal rejected")

    with open(os.path.join(outdir, "manifest.json"), "w", encoding="utf-8", newline="\n") as fh:
        json.dump(manifest, fh, ensure_ascii=False, indent=2)
        fh.write("\n")
    print(f"wrote {len(manifest['fixtures'])} fixtures to {outdir}")
    return 0


def verify_zip(zip_path, password, src_dir):
    with open(zip_path, "rb") as fh:
        data = fh.read()
    entries, stats = read_zip(data, password)
    expected = {}
    for root, _, files in os.walk(src_dir):
        for fn in files:
            full = os.path.join(root, fn)
            rel = os.path.relpath(full, src_dir).replace(os.sep, "/")
            with open(full, "rb") as fh:
                expected[rel] = fh.read()
    if set(entries) != set(expected):
        missing = sorted(set(expected) - set(entries))
        extra = sorted(set(entries) - set(expected))
        raise ValueError(f"file set mismatch missing={missing} extra={extra}")
    for rel in sorted(expected):
        if entries[rel] != expected[rel]:
            raise ValueError(f"content mismatch: {rel} ({len(entries[rel])} vs {len(expected[rel])})")
    total = sum(len(v) for v in entries.values())
    print(
        f"OK {os.path.basename(zip_path)}: {len(entries)} files, {total} bytes, "
        f"aes={stats['aes']}, plain={stats['plain']}, zip64_entries={stats['zip64_entries']}"
    )
    return 0


def main():
    args = sys.argv[1:]
    if len(args) >= 4 and args[0] == "verify":
        try:
            return verify_zip(args[1], args[2], args[3])
        except Exception as exc:
            return die(f"VERIFY FAILED {args[1]}: {exc}")
    if len(args) >= 2 and args[0] == "gen-fixtures":
        return gen_fixtures(args[1])
    return die(__doc__ or "bad args", 2)


if __name__ == "__main__":
    sys.exit(main())
