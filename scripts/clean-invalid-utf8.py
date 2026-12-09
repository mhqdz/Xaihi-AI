#!/usr/bin/env python3
"""清理历史数据里非法的 UTF-8（只修 messages.content）。

为什么需要它：2026-12-09 查出 websvc 的搜索摘要按**字节**截断（`c[:200]`），
会把多字节汉字劈成半个，非法字节原样进了 SQLite。这类消息在下次重新加载时
和内存里的那份字节不一致，导致模型侧前缀缓存**每轮全部作废**（conv 1475 实测
首跳从 0 重算、耗时 200 秒）。源头已在 websvc 修好（改按 rune 截断），
这个脚本只负责把已经写坏的老数据洗成合法 UTF-8。

用法：
    scripts/clean-invalid-utf8.py            # 只报告，不改
    scripts/clean-invalid-utf8.py --apply    # 真的写回
    XAIHI_DATA_DIR=/tmp/x scripts/clean-invalid-utf8.py --apply

替换规则：非法字节按 UTF-8 解成 U+FFFD（和 Go json.Marshal 的行为一致），
不改正文其它内容；修完再读同一行，字节就稳定了。
"""
import os
import sqlite3
import sys


def db_path() -> str:
    root = os.environ.get("XAIHI_DATA_DIR") or os.path.join(os.path.expanduser("~"), ".data", "xaihi")
    return os.path.join(root, "xaihi.db")


def main() -> int:
    apply = "--apply" in sys.argv[1:]
    path = db_path()
    if not os.path.exists(path):
        print(f"找不到数据库：{path}")
        return 1

    # text_factory=bytes：读出来的是原始字节，才能判断是不是合法 UTF-8
    con = sqlite3.connect(path)
    con.text_factory = bytes
    rows = con.execute("select conv_id, seq, role, content from messages").fetchall()

    bad = []
    for conv, seq, role, content in rows:
        if content is None:
            continue
        try:
            content.decode("utf-8")
        except UnicodeDecodeError as e:
            bad.append((conv, seq, role, content, e.start))

    print(f"数据库：{path}")
    print(f"消息总数 {len(rows)}，非法 UTF-8 {len(bad)} 条")
    for conv, seq, role, _, at in bad[:20]:
        print(f"  conv={conv} seq={seq} role={role} 首个非法字节偏移={at}")
    if len(bad) > 20:
        print(f"  …还有 {len(bad) - 20} 条")

    if not bad:
        return 0
    if not apply:
        print("\n只是报告，没有写入。加 --apply 才会修。")
        return 0

    for conv, seq, role, content, _ in bad:
        fixed = content.decode("utf-8", "replace").encode("utf-8")
        con.execute("update messages set content=? where conv_id=? and seq=?", (fixed, conv, seq))
    con.commit()

    left = 0
    for conv, seq, role, content in con.execute("select conv_id, seq, role, content from messages"):
        if content is None:
            continue
        try:
            content.decode("utf-8")
        except UnicodeDecodeError:
            left += 1
    con.close()
    print(f"\n已修 {len(bad)} 条，剩余非法 {left} 条")
    return 0 if left == 0 else 2


if __name__ == "__main__":
    raise SystemExit(main())
