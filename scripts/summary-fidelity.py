#!/usr/bin/env python3
"""摘要保真度基线：压缩掉了多少"精确事实"。

思路不依赖模型打分：从被压缩区间里机械地抽出四类必须活下来的东西，
再看它们有多少还留在摘要里。

  路径    文件/目录路径、unit 名       —— 改一个字就找不到
  端口    :8082、18400 这类数字        —— 记错就连不上
  报错    含 error/failed/400/500 的片段
  决策    含 不要/别/必须/改成/禁止 的用户原话

用法：
    scripts/summary-fidelity.py 1500
    scripts/summary-fidelity.py 1500 --upto 215 --verbose
"""
import argparse
import os
import re
import sqlite3
import sys

PATH_RE = re.compile(r"(?:~|/)?(?:[\w.@-]+/)+[\w.@-]+\.(?:go|js|jsx|ts|tsx|json|md|sh|py|service|timer|db|conf|ya?ml|txt|toml|css)")
PORT_RE = re.compile(r"(?:端口|port|127\.0\.0\.1:)\s*[:：]?\s*(\d{2,5})|:(\d{4,5})\b", re.I)
ERR_RE = re.compile(r"[^\n]*(?:error|failed|失败|报错|400|401|403|404|500|502|503|panic|exception)[^\n]*", re.I)
DECIDE_RE = re.compile(r"[^\n]*(?:不要|别用|不能|必须|改成|禁止|以后都|记得)[^\n]*")


def db_path() -> str:
    root = os.environ.get("XAIHI_DATA_DIR") or os.path.join(os.path.expanduser("~"), ".data", "xaihi")
    return os.path.join(root, "xaihi.db")


def facts(text: str) -> dict:
    out = {"path": set(), "port": set(), "error": set(), "decide": set()}
    for m in PATH_RE.finditer(text):
        p = m.group(0).strip("()（）[],，。")
        if len(p) > 6:
            out["path"].add(p)
    for m in PORT_RE.finditer(text):
        out["port"].add(m.group(1) or m.group(2))
    for m in ERR_RE.finditer(text):
        line = m.group(0).strip()
        for frag in re.split(r"[：:]\s*", line, maxsplit=1)[1:]:
            f = frag.strip()[:80]
            if len(f) > 8:
                out["error"].add(f)
    for m in DECIDE_RE.finditer(text):
        line = m.group(0).strip()
        if 6 < len(line) <= 120:
            out["decide"].add(line)
    return out


def keep_ratio(items: set, summary: str, kind: str = "") -> tuple:
    """返回 (命中数, 总数, 命中的样例)。

    匹配分两档，两档都算"留下来了"：
      严格：整串原样出现（最理想）
      宽松：路径比 basename、端口按数字边界、报错/决策按最长关键词
    摘要里合法地缩写路径（只写 basename）不该算丢。
    """
    hit, samples = 0, []
    for it in items:
        ok = it in summary
        if not ok:
            if kind == "path":
                base = it.rsplit("/", 1)[-1]
                ok = len(base) >= 5 and base in summary
            elif kind == "port":
                ok = re.search(r"(?<!\d)" + re.escape(it) + r"(?!\d)", summary) is not None
            else:
                toks = [t for t in re.split(r"[\s,，:：()（）]+", it) if len(t) >= 4]
                if toks:
                    ok = max(toks, key=len) in summary
        if ok:
            hit += 1
            samples.append(it)
    return hit, len(items), samples


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("conv")
    ap.add_argument("--upto", type=int, default=0, help="摘要覆盖到第几条（默认读库里的 summary_upto）")
    ap.add_argument("--verbose", action="store_true")
    a = ap.parse_args()

    con = sqlite3.connect(db_path())
    con.text_factory = lambda b: b.decode("utf-8", "replace")  # 字段可能是历史脏数据
    row = con.execute("select summary, summary_upto from conversations where id=?", (a.conv,)).fetchone()
    if not row:
        print("没有这个会话")
        return 1
    summary, upto = row[0], row[1] or 0
    if isinstance(summary, bytes):
        summary = summary.decode("utf-8", "replace")
    summary = summary or ""
    if a.upto:
        upto = a.upto
    if not summary:
        print("该会话没有摘要，无法评估")
        return 1
    if upto <= 0:
        print("没有 summary_upto，用 --upto 指定被压缩到第几条")
        return 1

    msgs = con.execute(
        "select seq, role, content from messages where conv_id=? and seq<=? order by seq", (a.conv, upto)
    ).fetchall()
    def as_text(v):
        if isinstance(v, bytes):
            return v.decode("utf-8", "replace")
        return v or ""

    text = "\n".join(as_text(c) for _, _, c in msgs)
    src_chars = len(text)
    f = facts(text)

    print(f"会话 {a.conv}：被压缩 seq 1..{upto}（{len(msgs)} 条，{src_chars:,} 字符）")
    print(f"摘要 {len(summary):,} 字符（压缩比 {src_chars / max(1, len(summary)):.1f} : 1）")
    print(f"摘要覆盖 seq 1..{upto}，其后还有未压缩的消息\n")

    total_hit = total = 0
    for kind, label in (("path", "路径"), ("port", "端口"), ("error", "报错"), ("decide", "决策/用户原话")):
        hit, n, samples = keep_ratio(f[kind], summary, kind)
        total_hit += hit
        total += n
        pct = hit * 100 / n if n else 0
        print(f"{label:12s} {hit:3d}/{n:3d}  留存 {pct:5.1f}%")
        if a.verbose:
            for s in list(f[kind])[:8]:
                mark = "✓" if s in samples else "✗"
                print(f"    {mark} {s[:90]}")
    print(f"\n合计留存 {total_hit}/{total} = {total_hit * 100 / max(1, total):.1f}%（下界：只统计可机械抽取的事实）")

    # 反向：摘要里写的路径/端口/数字，有多少能在原文里找到（防编造）
    sf = facts(summary)
    fake = [x for x in sf["path"] if x not in text and x.rsplit("/", 1)[-1] not in text]
    print(f"摘要中路径 {len(sf['path'])} 条，原文里找不到的 {len(fake)} 条")
    for x in fake[:5]:
        print(f"    ? {x}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
