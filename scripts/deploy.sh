#!/usr/bin/env bash
# xaihi 部署：构建后端 → 构建前端 → 重启 → 健康检查（失败自动回滚二进制）
# 用法：scripts/deploy.sh [--no-front] [--no-plugins] [--only-web]
#
#   --no-front    只构建后端（不碰前端产物）
#   --no-plugins  不同步插件清单
#   --only-web    只构建前端，不构建/不部署/不重启服务
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$HOME/.local/bin/xaihi"
TMP="/tmp/xaihi.new.$$"
UNIT="xaihi"
PORT=18400
WEB="$ROOT/web"

say() { printf '  %s\n' "$*"; }

NO_FRONT=0
NO_PLUGINS=0
ONLY_WEB=0
for a in "$@"; do
  case "$a" in
    --no-front) NO_FRONT=1 ;;
    --no-plugins) NO_PLUGINS=1 ;;
    --only-web) ONLY_WEB=1 ;;
    *) printf '未知参数：%s\n' "$a" >&2; exit 2 ;;
  esac
done

# 回滚：把上一版二进制放回去并重启（健康检查失败时用）
rollback() {
  if [ ! -f "$BIN.prev" ]; then
    say "没有可回滚的旧二进制（$BIN.prev 不存在）"
    return 0
  fi
  say "回滚到上一个二进制…"
  cp -f "$BIN.prev" "$BIN"
  chmod +x "$BIN"
  systemctl --user restart "$UNIT" || true
  sleep 2
  say "已回滚（$BIN.prev）"
}

# 1) 后端
build_go() {
  say "构建后端…"
  cd "$ROOT"
  export PATH="$PATH:/usr/local/go/bin"
  # 把 commit 短 id 嵌进二进制：部署后 `xaihi version` 能确认跑的是哪个提交
  VER="$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || true)"
  [ -n "$VER" ] || VER="unknown"
  # 只认已跟踪文件的改动：未跟踪的临时目录（.tmp-*）不该把版本标成 dirty
  if ! git -C "$ROOT" diff-index --quiet HEAD -- 2>/dev/null; then
    VER="$VER-dirty"
  fi
  go build -o "$TMP" -ldflags "-X main.version=$VER" ./cmd/xaihi
  say "  ok: $(du -h "$TMP" | cut -f1) · version=$VER"
}

# 2) 前端（原子构建：先写 dist.new，成功后才替换 dist；
#    构建失败时线上 dist 原样不动，页面不会白屏）
build_web() {
  say "构建前端…"
  cd "$WEB"
  rm -rf dist.new dist.old
  # 只有确实需要联网安装时才用代理；构建本身不需要
  npm run build -- --outDir dist.new --emptyOutDir 2>&1 | tail -2 | sed 's/^/  /'
  if [ ! -f dist.new/index.html ]; then
    say "构建产物不完整（缺 dist.new/index.html）✗"
    rm -rf dist.new
    exit 1
  fi
  [ -d dist ] && mv dist dist.old
  mv dist.new dist
  rm -rf dist.old
  say "  ok: $(ls dist/assets | tr '\n' ' ')"
}

# 3) 替换二进制并重启（先构建成功再停服务，把停机时间压到最小）
deploy_bin() {
  say "部署二进制…"
  if [ -f "$BIN" ]; then
    cp -f "$BIN" "$BIN.prev"
  fi
  systemctl --user stop "$UNIT" || true
  if ! cp -f "$TMP" "$BIN"; then
    say "复制二进制失败 ✗"
    rollback
    exit 1
  fi
  chmod +x "$BIN"
  rm -f "$TMP"
  if ! systemctl --user start "$UNIT"; then
    say "服务启动失败 ✗"
    rollback
    exit 1
  fi
  sleep 2
}

# 4) 插件清单：仓库模板 → ~/.data/xaihi/tools.d（替换 @REPO@ 为实际仓库路径）
sync_plugins() {
  say "同步插件清单…"
  DEST="$HOME/.data/xaihi/tools.d"
  mkdir -p "$DEST"
  n=0
  for tpl in "$ROOT"/scripts/tools.d/*.json; do
    [ -e "$tpl" ] || continue
    name="$(basename "$tpl")"
    tmp="$(mktemp)"
    sed "s#@REPO@#$ROOT#g" "$tpl" > "$tmp"
    if [ -f "$DEST/$name" ] && ! cmp -s "$tmp" "$DEST/$name"; then
      cp -f "$DEST/$name" "$DEST/$name.bak-$(date +%Y%m%d-%H%M%S)"
      say "  更新 $name（旧文件已备份）"
    fi
    cp -f "$tmp" "$DEST/$name"
    rm -f "$tmp"
    n=$((n+1))
  done
  say "  清单 $n 个 → $DEST"
}

# 5) 健康检查（失败自动回滚）
health_check() {
  code=$(curl -s --noproxy '*' -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/api/health" || true)
  if [ "$code" = "200" ]; then
    say "健康检查通过（$PORT → $code）✓"
    return 0
  fi
  say "健康检查失败（$PORT → $code）✗"
  rollback
  systemctl --user status "$UNIT" --no-pager -n 15 || true
  exit 1
}

if [ "$ONLY_WEB" = 1 ]; then
  build_web
  exit 0
fi

build_go
[ "$NO_FRONT" = 1 ] || build_web
deploy_bin
[ "$NO_PLUGINS" = 1 ] || sync_plugins
health_check
