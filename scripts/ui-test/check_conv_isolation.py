#!/usr/bin/env python3
"""前端跨会话行为检查（真实浏览器，Firefox + geckodriver）。

覆盖 docs/AUDIT.md 里的 U-3 / U-4 和 FIXLIST 的 F-14：
  U-3  会话 A 生成中，新建会话后仍能发消息（以前 busy 是全局的，发不出去）
  U-4  不同会话的消息不串台（A 的正文/工具卡不会出现在 B 的视图里）
  F-14 只贴图不写字时，发送按钮可用

依赖：geckodriver（~/.local/bin 或 PATH）、firefox、服务的 WebDir 为当前仓库的 web/dist。
会真的调用模型（默认 profile 走本地 llm-local），跑完自动删掉测试会话。

用法：
    scripts/ui-test/check_conv_isolation.py [--profile llm-local] [--keep]
"""

import argparse
import base64
import json
import os
import shutil
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request

BASE = "http://127.0.0.1:18400"
DATA_DB = os.path.expanduser("~/.data/xaihi/xaihi.db")

FAIL = []


def check(name, ok, detail=""):
    print(("  ✓ " if ok else "  ✗ ") + name + (("  " + detail) if detail else ""))
    if not ok:
        FAIL.append(name)


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


class Driver:
    def __init__(self, port):
        self.base = "http://127.0.0.1:%d" % port
        self.sid = None

    def _req(self, path, body=None, method="POST", timeout=120):
        url = self.base + (("/session/" + self.sid) if self.sid else "") + path
        data = json.dumps(body if body is not None else {}).encode()
        req = urllib.request.Request(url, data=data,
                                     headers={"Content-Type": "application/json"}, method=method)
        try:
            return json.load(urllib.request.urlopen(req, timeout=timeout))["value"]
        except urllib.error.HTTPError as e:
            raise RuntimeError("webdriver %s: %s" % (path, e.read().decode()[:300]))

    def start(self, width=1400, height=1000):
        for _ in range(50):
            try:
                urllib.request.urlopen(self.base + "/status", timeout=1)
                break
            except Exception:
                time.sleep(0.2)
        v = self._req("/session", {"capabilities": {"alwaysMatch": {
            "browserName": "firefox",
            "moz:firefoxOptions": {"args": ["-headless",
                                            "--width=%d" % width, "--height=%d" % height]}}}})
        self.sid = v["sessionId"]

    def goto(self, url):
        return self._req("/url", {"url": url})

    def js(self, script, *args):
        return self._req("/execute/sync", {"script": script, "args": list(args)})

    def find(self, css):
        v = self._req("/element", {"using": "css selector", "value": css})
        return v.get("element-6066-11e4-a52e-4f735466cecf")

    def type(self, css, text):
        e = self.find(css)
        if not e:
            raise RuntimeError("找不到元素 " + css)
        return self._req("/element/%s/value" % e, {"text": text})

    def quit(self):
        try:
            self._req("/", method="DELETE")
        except Exception:
            pass


def delete_conv(conv_id):
    try:
        subprocess.run(["xaihi", "rm", str(conv_id), "--hard"],
                       capture_output=True, timeout=30)
    except Exception as e:
        print("  ! 清理会话 %s 失败：%s" % (conv_id, e))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--profile", default="llm-local")
    ap.add_argument("--keep", action="store_true", help="跑完不删测试会话")
    args = ap.parse_args()

    gecko = shutil.which("geckodriver") or os.path.expanduser("~/.local/bin/geckodriver")
    if not os.path.exists(gecko):
        print("找不到 geckodriver（Firefox 的 WebDriver）"); return 2

    port = free_port()
    proc = subprocess.Popen([gecko, "--port", str(port)],
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    d = Driver(port)
    created = []
    try:
        d.start()
        d.goto(BASE)
        time.sleep(2)
        if not d.js("return !!document.querySelector('textarea');"):
            print("页面没有输入框：前端没构建好，或服务没起来"); return 2

        # 选 profile（页面上的 select）
        d.js("""
          const sel = document.querySelector('.composer .pick select');
          if (!sel) return false;
          sel.value = arguments[0];
          sel.dispatchEvent(new Event('change', {bubbles: true}));
          return true;""", args.profile)
        time.sleep(0.3)

        # ---- U-3：A 生成中，新建会话还能发 ----
        print("U-3 生成中新建会话仍可发送")
        d.js("document.querySelector('.new-conv, [aria-label=\"新会话\"]').click();")
        time.sleep(0.4)
        d.type("textarea", "只回复两个字：甲一")
        d.type("textarea", "\ue007")
        time.sleep(1.5)
        a_url = d.js("return location.search;")
        check("A 已开始生成（URL 带 conv）", "?conv=" in (a_url or ""), a_url or "")
        busy = d.js("return !!document.querySelector('button.send.stop, button.send.interject');")
        check("生成中按钮是中止/插话", bool(busy))

        d.js("document.querySelector('.new-conv, [aria-label=\"新会话\"]').click();")
        time.sleep(0.4)
        d.type("textarea", "只回复两个字：乙一")
        d.type("textarea", "\ue007")
        time.sleep(2.0)
        b_url = d.js("return location.search;")
        b_conv = (b_url or "").split("conv=")[-1]
        check("B 发送成功（新建了会话）", "?conv=" in (b_url or ""), b_url or "")
        if "?conv=" in (a_url or ""):
            created.append((a_url or "").split("conv=")[-1])
        if b_conv:
            created.append(b_conv)

        # ---- U-4：两个会话互不污染 ----
        print("U-4 跨会话不串台")
        time.sleep(8)   # 等两边都生成完
        bt = d.js("return (document.querySelector('.thread')||document.body).innerText;")
        check("B 的正文只有乙", ("乙" in bt) and ("甲一" not in bt), (bt or "")[:60].replace("\n", " "))

        d.goto(BASE + "/?conv=" + created[0])
        time.sleep(2.5)
        at = d.js("return (document.querySelector('.thread')||document.body).innerText;")
        check("A 的正文只有甲", ("甲" in at) and ("乙一" not in at), (at or "")[:60].replace("\n", " "))

        # ---- F-14：只贴图时按钮可用 ----
        print("F-14 只贴图也能点发送")
        d.js("""
          const ta = document.querySelector('textarea');
          const b64 = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==';
          const bin = atob(b64), arr = new Uint8Array(bin.length);
          for (let i = 0; i < bin.length; i++) arr[i] = bin.charCodeAt(i);
          const file = new File([arr], 'p.png', {type: 'image/png'});
          const dt = new DataTransfer(); dt.items.add(file);
          const ev = new ClipboardEvent('paste', {bubbles: true, cancelable: true});
          Object.defineProperty(ev, 'clipboardData', {value: dt});
          ta.focus(); ta.dispatchEvent(ev);
          return true;""")
        time.sleep(1.0)
        st = d.js("""
          const b = document.querySelector('button.send');
          return {thumbs: document.querySelectorAll('.paste-imgs .pi').length,
                  disabled: b ? b.disabled : null};""") or {}
        check("出现缩略图", st.get("thumbs", 0) >= 1, "thumbs=%s" % st.get("thumbs"))
        check("发送按钮可用", st.get("disabled") is False)

        errs = d.js("return (window.__errs || []);")
        check("没有未捕获 JS 错误", not errs, str(errs)[:80])
    finally:
        d.quit()
        proc.terminate()
        if not args.keep:
            for c in dict.fromkeys(created):
                if c:
                    delete_conv(c)

    print()
    if FAIL:
        print("失败 %d 项：%s" % (len(FAIL), "；".join(FAIL)))
        return 1
    print("全部通过")
    return 0


if __name__ == "__main__":
    sys.exit(main())
