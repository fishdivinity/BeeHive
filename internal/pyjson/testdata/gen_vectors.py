#!/usr/bin/env python3
"""生成 internal/pyjson/testdata/vectors.json（Python json.dumps 真 oracle）。

用法（仓库根目录）：
    python internal/pyjson/testdata/gen_vectors.py

每个用例记录：
  - input: 输入 JSON 文本（Python 侧 json.loads 后再 dumps；Go 侧 DecodeOrdered 后 Marshal）
  - options: ensure_ascii / sort_keys / separators / indent / allow_nan
  - expected: Python json.dumps 的输出文本（UTF-8）
  - expect_error: allow_nan=False 且输入含 NaN/Infinity 时为 true

语料只依赖 Python 标准库，输出确定性（随机位模式使用固定种子）。
"""

from __future__ import annotations

import hashlib
import json
import random
import struct
import sys
from pathlib import Path

CASES: list[dict] = []


def add(
    name: str,
    input_text: str,
    *,
    ensure_ascii: bool = True,
    sort_keys: bool = False,
    separators: tuple[str, str] | None = None,
    indent: int | None = None,
    allow_nan: bool = True,
) -> None:
    obj = json.loads(input_text)
    kwargs: dict = {
        "ensure_ascii": ensure_ascii,
        "sort_keys": sort_keys,
        "allow_nan": allow_nan,
    }
    if separators is not None:
        kwargs["separators"] = separators
    if indent is not None:
        kwargs["indent"] = indent
    expect_error = False
    expected = ""
    try:
        expected = json.dumps(obj, **kwargs)
    except ValueError:
        expect_error = True
    CASES.append(
        {
            "name": name,
            "input": input_text,
            "options": {
                "ensure_ascii": ensure_ascii,
                "sort_keys": sort_keys,
                "separators": list(separators) if separators is not None else None,
                "indent": indent,
                "allow_nan": allow_nan,
            },
            "expect_error": expect_error,
            "expected": expected,
        }
    )


def both_ascii(name: str, input_text: str, **kw) -> None:
    add(f"{name}/ensure_ascii=True", input_text, ensure_ascii=True, **kw)
    add(f"{name}/ensure_ascii=False", input_text, ensure_ascii=False, **kw)


def jstr(s: str) -> str:
    return json.dumps(s, ensure_ascii=False)


def build_string_cases() -> None:
    both_ascii("str/ascii_quotes_backslash_slash", jstr('a"b\\c/d'))
    both_ascii("str/html_chars", jstr("<script>alert('x & y')</script> & /"))
    both_ascii("str/chinese", jstr("中文测试：你好，世界"))
    both_ascii("str/emoji_surrogate_pairs", jstr("😀🚀👨‍👩‍👧‍👦\U0010ffff"))
    both_ascii("str/line_separators", jstr("a\u2028b\u2029c"))
    both_ascii("str/del_and_c1", jstr("\x7f\u0080\u009f\u00a0\u00ff"))
    both_ascii("str/all_controls_0x00_0x1f", jstr("".join(chr(i) for i in range(0x20))))
    both_ascii("str/short_escapes", jstr("\b\f\n\r\t\"\\/"))
    both_ascii("str/combining_rtl_bom_uffff", jstr("e\u0301 \u05d0\u05d1 \u00a0 \ufeff \uffff"))
    both_ascii("str/space_and_tilde", jstr(" ~!@#$%^&*()_+`-=[]{}|;':,.<>?"))
    both_ascii("str/empty", '""')
    both_ascii("str/single_chars_0x7e_0x7f_0x80", jstr("~\x7f\u0080"))

    # 键含非 ASCII 与转义字符
    obj = {
        "中文键": 1,
        'a"b\\c': 2,
        "\n": 3,
        "😀": 4,
        "\u2028": 5,
        "<&>": 6,
        "": 7,
    }
    text = json.dumps(obj, ensure_ascii=False)
    both_ascii("keys/special_unicode", text)
    both_ascii("keys/special_unicode_sorted", text, sort_keys=True)

    # sort_keys 的码点序（空串、ASCII、Latin-1、U+2028、CJK、非 BMP 混合）
    sort_obj = {
        "é": 1,
        "z": 2,
        "中": 3,
        "😀": 4,
        "A": 5,
        "a": 6,
        "": 7,
        "\u2028": 8,
        "\x01": 9,
        "\x7f": 10,
        "Z": 11,
    }
    sort_text = json.dumps(sort_obj, ensure_ascii=False)
    add("keys/sort_codepoint/ensure_ascii=True", sort_text, ensure_ascii=True, sort_keys=True)
    add("keys/sort_codepoint/ensure_ascii=False", sort_text, ensure_ascii=False, sort_keys=True)

    # 输入含 \uXXXX 转义（含代理对）解析后再 dumps
    both_ascii("str/input_unicode_escapes", '{"\\u4e2d\\u6587":"\\ud83d\\ude00","a\\/b":"\\/"}')
    both_ascii(
        "str/input_lower_upper_hex_escapes",
        '["\\u00e9\\u00C9\\u2028","\\uD83D\\uDE00"]',
    )


def build_number_cases() -> None:
    ints = [
        "0",
        "-0",
        "1",
        "-1",
        "42",
        "9007199254740993",
        "9223372036854775807",
        "9223372036854775808",
        "-9223372036854775808",
        "-9223372036854775809",
        "18446744073709551615",
        "18446744073709551616",
        "1234567890123456789012345678901234567890",
        "-1234567890123456789012345678901234567890",
        "1" + "0" * 100,
        "-" + "9" * 80,
    ]
    add("num/int_array", "[" + ", ".join(ints) + "]")
    add("num/int_array_sorted_keys_irrelevant", '{"big":' + ints[-2] + ',"neg":' + ints[-1] + "}")

    floats = [
        "0.0",
        "-0.0",
        "1.0",
        "-1.0",
        "100.0",
        "1e2",
        "1.50",
        "1E-2",
        "1e3",
        "1E+3",
        "1e15",
        "1e16",
        "1e-4",
        "1e-5",
        "1e-7",
        "0.30000000000000004",
        "5e-324",
        "4.9406564584124654e-324",
        "2.4703282292062328e-324",
        "2.2250738585072014e-308",
        "2.225073858507201e-308",
        "1.7976931348623157e308",
        "1.7976931348623159e308",
        "1234567890123456.0",
        "123456789012345.6",
        "1e20",
        "1e21",
        "1e100",
        "1e-10",
        "0.0001",
        "0.00001",
        "2.5e-5",
        "1e400",
        "-1e400",
        "1e-400",
        "-1e-400",
        "3.141592653589793",
        "2.718281828459045",
        "0.1",
        "0.2",
        "123.456",
        "999999999999999.9",
        "9999999999999999.0",
        "1.2345678901234567e+16",
        "-2.5",
        "6.02214076e23",
        "1.602176634e-19",
        "1000000000000000.0",
        "0.00010000000000000002",
        "-0.0001",
        "-1e-5",
    ]
    add("num/float_array", "[" + ", ".join(floats) + "]")

    # 特殊常量（Python 默认接受）
    add("num/nan_inf_default", "[NaN, Infinity, -Infinity]")
    add("num/nan_inf_allow_nan_false", "[NaN, Infinity, -Infinity]", allow_nan=False)
    add("num/nan_only_allow_nan_false", "NaN", allow_nan=False)
    add("num/pos_inf_allow_nan_false", "Infinity", allow_nan=False)
    add("num/neg_inf_allow_nan_false", "-Infinity", allow_nan=False)
    add("num/overflow_allow_nan_false", "1e400", allow_nan=False)
    add("num/object_with_nan", '{"ok": 1.0, "bad": NaN}')
    add("num/object_with_nan_false", '{"ok": 1.0, "bad": NaN}', allow_nan=False)
    add("num/float_nested", '{"f": [1.0, 1e16, -0.0, 1e-05], "i": [1, 1e2]}')

    # 固定种子的随机位模式（确定性）与随机大整数
    rng = random.Random(20261221)
    random_floats: list[float] = []
    while len(random_floats) < 240:
        bits = rng.getrandbits(64)
        (x,) = struct.unpack("<d", bits.to_bytes(8, "little"))
        if x != x or x in (float("inf"), float("-inf")):
            continue
        random_floats.append(x)
    add("num/random_float_bits", "[" + ", ".join(repr(x) for x in random_floats) + "]")

    random_ints: list[str] = []
    for _ in range(60):
        bits = rng.randint(1, 320)
        value = rng.getrandbits(bits)
        if rng.random() < 0.5:
            value = -value
        random_ints.append(str(value))
    add("num/random_big_ints", "[" + ", ".join(random_ints) + "]")

    # 数字规范化样例：大整数、浮点、指数与负零的规范化输出
    add(
        "num/l4_normalization/sort_asc",
        '{"a": [1e2, 1.50, 1E-2, 1e16, 1e15, 1e-05, 0.0001, 9007199254740993, -0, -0.0]}',
        ensure_ascii=False,
        sort_keys=True,
    )


def build_structure_cases() -> None:
    add("struct/nested", '{"a":{"b":{"c":[1,[2,{"d":null}],[]]}},"e":{},"f":[]}')
    both_ascii("struct/empty_containers", '[{}, [], {"a": {}, "b": []}, ""]')
    both_ascii(
        "struct/tristate",
        '{"present":"", "zero":0, "false":false, "null":null, "empty_list":[], "empty_obj":{}, "missing_sibling":1}',
    )
    both_ascii("struct/mixed_array", '[1, 1.0, "1", true, false, null, [], {}, [1.0]]')
    both_ascii("struct/duplicate_keys", '{"b":1,"a":2,"b":3,"c":{"x":1,"x":2},"a":4}')
    both_ascii("struct/numeric_string_keys", '{"1":1,"10":2,"2":3,"01":4}')
    both_ascii("struct/bools_nulls", "[true, false, null]")
    both_ascii("struct/unicode_escaped_keys", '{"a\\tb":1,"\\u0000":2,"quote\\"key":3}')
    add(
        "struct/deep_nesting",
        '{"l1":{"l2":[{"l3":[[[{"l4":"deep<&>中文"}]]]}]}}',
        ensure_ascii=False,
        sort_keys=True,
    )


def build_option_cases() -> None:
    payload = (
        '{"b": [1, 1.0, 1e16, 1e-05, -0.0, 9007199254740993, 123456789012345678901234567890],'
        ' "a": {"z": null, "y": true, "x": "<&>"},'
        ' "中文": "值<&>\\u2028\\u2029\\u007f😀",'
        ' "ctl": "a\\n\\t\\u0001",'
        ' "empty_obj": {}, "empty_arr": [], "float": 100.0}'
    )
    combos: list[tuple[str, dict]] = [
        ("defaults", {}),
        ("ensure_ascii_false", {"ensure_ascii": False}),
        ("sort_keys", {"sort_keys": True}),
        ("sort_keys_ensure_ascii_false", {"sort_keys": True, "ensure_ascii": False}),
        ("compact", {"separators": (",", ":")}),
        ("compact_ensure_ascii_false", {"separators": (",", ":"), "ensure_ascii": False}),
        (
            "compact_sort_keys_ensure_ascii_false",
            {"separators": (",", ":"), "sort_keys": True, "ensure_ascii": False},
        ),
        ("explicit_default_separators", {"separators": (", ", ": ")}),
        ("indent2", {"indent": 2}),
        ("indent2_ensure_ascii_false", {"indent": 2, "ensure_ascii": False}),
        (
            "indent2_sort_keys_ensure_ascii_false",
            {"indent": 2, "sort_keys": True, "ensure_ascii": False},
        ),
        ("indent4_sort_keys", {"indent": 4, "sort_keys": True}),
        ("indent2_compact", {"indent": 2, "separators": (",", ":")}),
        ("indent2_explicit_spaces", {"indent": 2, "separators": (", ", ": ")}),
        (
            "indent2_compact_sort_keys_ensure_ascii_false",
            {
                "indent": 2,
                "separators": (",", ":"),
                "sort_keys": True,
                "ensure_ascii": False,
            },
        ),
    ]
    for name, kw in combos:
        add(f"opt/{name}", payload, **kw)
    add("opt/indent2_empty_obj_arr", '{"a": {}, "b": []}', indent=2)
    add("opt/indent2_nested_arrays", "[[1, [2, 3]], [], {}]", indent=2)
    add("opt/indent2_with_nan", '{"b": NaN, "a": 1.0}', indent=2)
    add("opt/compact_with_nan", '{"b": NaN, "a": 1.0}', separators=(",", ":"))


def build_site_cases() -> None:
    # 真实落盘点的形态（不依赖上游服务，只锁定 Python 侧字节口径）。
    add(
        "site/profile_appearance/ensure_ascii_false_sort_keys",
        '{"theme": "dark", "primaryColor": "#123456", "fontScale": 1.0, "density": 1e2,'
        ' "note": "中文<&>\\u2028", "nested": {"b": 2, "a": [1.50, -0.0, 9007199254740993]}}',
        ensure_ascii=False,
        sort_keys=True,
    )
    add(
        "site/profile_ai_config/ensure_ascii_false_sort_keys",
        '{"providers": [{"id": "openai", "label": "OpenAI<兼容>", "enabled": true,'
        ' "temperature": 1.0, "maxTokens": 4096}], "default": null, "version": 2}',
        ensure_ascii=False,
        sort_keys=True,
    )
    add(
        "site/attachments_json/default_dumps_order_preserved",
        '[{"cloudFileId": "att_1", "name": "收据<2026>.jpg", "sizeBytes": 123, "mimeType": "image/jpeg"},'
        ' {"cloudFileId": "att_2", "name": "😀.png", "sizeBytes": 1.0}]',
    )
    add(
        "site/tag_sync_ids_json/default_dumps",
        '["tag_b", "tag_a", "tag_中文"]',
    )
    add(
        "site/gc_hold_payload/default_dumps",
        '{"hold": true, "reason": "中文<&>", "until": "2026-12-22T00:00:00+00:00"}',
    )
    add(
        "site/admin_snapshot_content_wrapper/ensure_ascii_false",
        '{"content": "{\\"b\\": 1, \\"中文\\": \\"值<&>\\u2028\\"}"}',
        ensure_ascii=False,
    )
    admin_payload = (
        '{"b": [1, 1.0, 1e16, 1e-05, -0.0, 9007199254740993, 123456789012345678901234567890],'
        ' "a": {"z": null, "y": true, "x": "<&>"},'
        ' "中文": "值<&>\\u2028\\u2029", "ctl": "a\\n\\t\\u0001"}'
    )
    add(
        "site/admin_payload_text/ensure_ascii_false_sort_keys",
        admin_payload,
        ensure_ascii=False,
        sort_keys=True,
    )
    add(
        "site/admin_snapshot_json/ensure_ascii_false",
        admin_payload,
        ensure_ascii=False,
    )
    add(
        "site/admin_raw_preview/ensure_ascii_false",
        admin_payload,
        ensure_ascii=False,
    )
    add(
        "site/backup_meta_null_schedule/indent2",
        '{"schemaVersion": 1, "appVersion": "1.0.0", "createdAt": "2026-12-21T10:00:00+00:00",'
        ' "scheduleId": null, "scheduleName": null, "userId": "u_1", "includeAttachments": true}',
        indent=2,
    )
    add(
        "site/backup_meta_scheduled_unicode/indent2",
        '{"schemaVersion": 1, "appVersion": "1.0.0", "createdAt": "2026-12-21T10:00:00+00:00",'
        ' "scheduleId": 7, "scheduleName": "每日备份😀<&>", "userId": "u_1", "includeAttachments": false}',
        indent=2,
    )
    add(
        "site/backup_restore_status/indent2",
        '{"run_id": 12, "phase": "completed", "started_at": "2026-12-21T10:00:00+00:00",'
        ' "finished_at": "2026-12-21T10:00:05+00:00", "bytes_total": 1024, "bytes_downloaded": 1024,'
        ' "error_message": null, "extracted_path": "/tmp/restore", "source_remote_id": null,'
        ' "source_remote_name": null, "backup_filename": "备份<1>.zip"}',
        indent=2,
    )
    add(
        "site/restore_status_with_float/indent2",
        '{"run_id": 12, "phase": "running", "progress": 0.5, "bytes_total": 2048,'
        ' "bytes_downloaded": 1024, "error_message": null}',
        indent=2,
        ensure_ascii=False,
    )
    add(
        "site/sync_full_content/ensure_ascii_false",
        json.dumps(
            {
                "ledgerSyncId": "L1",
                "ledgerName": "日常账本",
                "currency": "CNY",
                "monthStartDay": 1,
                "count": 1,
                "items": [
                    {
                        "syncId": "tx_1",
                        "type": "expense",
                        "amount": 12.0,
                        "happenedAt": "2026-12-21T10:00:00+00:00",
                        "excludeFromStats": False,
                        "excludeFromBudget": False,
                        "note": "午餐<&>",
                        "categoryId": "cat_1",
                        "categoryName": "餐饮",
                        "categoryKind": "expense",
                        "accountId": "acc_1",
                        "accountName": "现金",
                        "tags": "午餐",
                        "tagIds": ["tag_1"],
                        "attachments": [
                            {
                                "fileName": "att_1_收据.jpg",
                                "originalName": "收据.jpg",
                                "fileSize": 123,
                                "mimeType": "image/jpeg",
                                "cloudFileId": "att_1",
                                "cloudSha256": "abc",
                                "sortOrder": 0,
                            }
                        ],
                        "txIndex": 2,
                        "createdByUserId": "u_1",
                        "currencyCode": "CNY",
                        "nativeAmount": 12.0,
                    }
                ],
                "accounts": [
                    {
                        "syncId": "acc_1",
                        "name": "现金",
                        "type": "cash",
                        "currency": "CNY",
                        "initialBalance": 100.0,
                        "hidden": False,
                    }
                ],
                "categories": [
                    {
                        "syncId": "cat_1",
                        "name": "餐饮",
                        "kind": "expense",
                        "level": 1,
                        "sortOrder": 1,
                    }
                ],
                "tags": [{"syncId": "tag_1", "name": "午餐", "color": "#FF0000"}],
                "budgets": [
                    {
                        "syncId": "bud_1",
                        "ledgerSyncId": "L1",
                        "type": "category",
                        "categoryId": "cat_1",
                        "amount": 1000.0,
                        "period": "monthly",
                        "startDay": 1,
                        "enabled": True,
                    }
                ],
            },
            ensure_ascii=False,
        ),
        ensure_ascii=False,
    )
    add("site/pat_scopes/default_dumps", '["read", "write", "mcp"]')
    add(
        "site/audit_detail/default_dumps",
        '{"detail": "登录 <ok> & 中文", "ip": "127.0.0.1", "ok": true}',
    )
    add(
        "site/sse_event/ensure_ascii_false",
        '{"type": "progress", "message": "正在处理 1/2 <&>", "percent": 50.0, "done": false}',
        ensure_ascii=False,
    )


def main() -> int:
    build_string_cases()
    build_number_cases()
    build_structure_cases()
    build_option_cases()
    build_site_cases()

    names = [c["name"] for c in CASES]
    assert len(names) == len(set(names)), "duplicate case names"

    doc = {
        "python_version": sys.version.split()[0],
        "python_implementation": sys.implementation.name,
        "float_repr_style": sys.float_repr_style,
        "generator": "internal/pyjson/testdata/gen_vectors.py",
        "count": len(CASES),
        "error_cases": sum(1 for c in CASES if c["expect_error"]),
        "cases": CASES,
    }
    out = Path(__file__).resolve().parent / "vectors.json"
    text = json.dumps(doc, ensure_ascii=False, indent=1) + "\n"
    out.write_bytes(text.encode("utf-8"))
    digest = hashlib.sha256(out.read_bytes()).hexdigest()
    manifest = {
        "generator": "internal/pyjson/testdata/gen_vectors.py",
        "command": "python internal/pyjson/testdata/gen_vectors.py",
        "python_version": doc["python_version"],
        "python_implementation": doc["python_implementation"],
        "float_repr_style": doc["float_repr_style"],
        "count": doc["count"],
        "error_cases": doc["error_cases"],
        "vectors_sha256": digest,
    }
    manifest_out = out.with_name("manifest.json")
    manifest_out.write_bytes(
        (json.dumps(manifest, ensure_ascii=False, indent=1) + "\n").encode("utf-8")
    )
    print(f"wrote {out} cases={doc['count']} error_cases={doc['error_cases']} sha256={digest}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
