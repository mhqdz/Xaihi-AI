// 流式缓冲：**按会话索引**，不是全局单例。
//
// 以前是 `live` 一个全局变量：会话 A 在后台跑时，A 的 delta 照样写进来，
// 用户切到 B 看到的是 A 的"生成中…"气泡。改成 Map<convKey, live> 后，
// 界面只订阅自己那个会话的 key，别的会话的流根本不会触发重渲染。
//
// 约定：store 里只放"尚未落库的当前一轮"；落库/该轮结束按 key 清。
import { useCallback, useSyncExternalStore } from 'react'

const keyOf = (k) => String(k ?? '')
const lives = new Map() // key → { role, content, reasoning, rsecs, at, seq }
const subs = new Map() // key → Set<fn>

function notify(key) {
  const s = subs.get(key)
  if (s) s.forEach(f => f())
}

export const stream = {
  get: (k) => lives.get(keyOf(k)) || null,
  set(k, v) {
    const key = keyOf(k)
    lives.set(key, v)
    notify(key)
  },
  patch(k, p) {
    const key = keyOf(k)
    lives.set(key, { ...(lives.get(key) || {}), ...p })
    notify(key)
  },
  clear(k) {
    if (k == null) {
      const keys = [...lives.keys()]
      lives.clear()
      keys.forEach(notify)
      return
    }
    const key = keyOf(k)
    lives.delete(key)
    notify(key)
  },
  // 迁移：新会话的临时 key → meta 里的真实 id
  move(from, to) {
    const a = keyOf(from)
    const b = keyOf(to)
    if (a === b) return
    if (lives.has(a)) {
      lives.set(b, lives.get(a))
      lives.delete(a)
    }
    notify(a)
    notify(b)
  },
  subscribe(k, f) {
    const key = keyOf(k)
    if (!subs.has(key)) subs.set(key, new Set())
    subs.get(key).add(f)
    return () => {
      const s = subs.get(key)
      if (s) s.delete(f)
    }
  },
  keys: () => [...lives.keys()],
}

// 组件里用：const live = useLiveMsg(convId)
export function useLiveMsg(k) {
  const sub = useCallback((f) => stream.subscribe(k, f), [k])
  const get = useCallback(() => stream.get(k), [k])
  return useSyncExternalStore(sub, get, get)
}

// 调试用（浏览器控制台可见）：__stream.get(convId)
if (typeof window !== 'undefined') window.__stream = stream
