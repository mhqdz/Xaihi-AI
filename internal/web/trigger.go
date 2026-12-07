package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"xaihi/internal/hook"
	"xaihi/internal/logx"
	"xaihi/internal/store"
)

// InitHooks 装载触发器：读 hooks/*.json，并接上"叫醒一轮"的动作。
//
// 触发后写进一个固定的「观察」会话 —— 不碰用户正在聊的会话（主流做法都是这样，
// ChatGPT 的定时任务也是每个任务独立会话）。
// NewHooks 建触发器管理器并把"叫醒一轮"接到本服务上。
// 由 main 调用（观察器也要用它触发内置事件），之后用 SetHooks 交给 Server。
// dbPath = xaihi.db（钩子定义已入库）；dir = 旧 hooks/ 目录（一次性迁移的来源）。
func (s *Server) NewHooks(dbPath, dir string) (*hook.Manager, error) {
	m, err := hook.Open(dbPath, dir, func(ctx context.Context, d hook.Def, text string) error {
		// 绑了会话就写回那个会话（在哪儿交代的事，就在哪儿回话）；
		// 没绑、或者那个会话已经没了，落到收件箱。
		conv := d.ConvID
		if conv <= 0 || !s.convExists(conv) {
			c, err := s.watchConv()
			if err != nil {
				return err
			}
			conv = c
		}
		err := s.runTurn(ctx, conv, text, "trigger:"+d.Name)
		// 绑定的会话正在生成：退回收件箱再跑一次。
		// 以前这里吞掉错误、恒返回 nil —— hook.Trigger 把"失败"当成功，
		// once 钩子直接归档，这次唤醒在库里一个字都没留下（F-19）。
		if errors.Is(err, errConvBusy) && conv == d.ConvID {
			c, e := s.watchConv()
			if e != nil {
				return err
			}
			logx.Warn("触发器 %s：会话 %d 正忙，改投收件箱 %d", d.Name, conv, c)
			return s.runTurn(ctx, c, text, "trigger:"+d.Name)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	// 到期未触发的钩子：醒到收件箱说一声 —— 静默失败在这里变成可见失败
	m.SetNotify(func(text string) {
		conv, err := s.watchConv()
		if err != nil {
			logx.Warn("钩子到期提醒发不出去: %v", err)
			return
		}
		if err := s.runTurn(context.Background(), conv, text, "hook-expired"); err != nil {
			logx.Warn("钩子到期提醒投递失败: %v", err)
		}
	})
	m.OnError(func(name string, err error) { logx.Warn("触发器 %s 执行失败: %v", name, err) })
	logx.Info("触发器已装载 %d 个：%s", len(m.Names()), strings.Join(m.Names(), ", "))
	return m, nil
}

// SetHooks 把管理器交给触发层（只挂在 unix socket 上，不上 TCP）
func (s *Server) SetHooks(m *hook.Manager) { s.hk = m }

// convExists：绑定的会话还在不在（归档/删了就兜底到收件箱）
func (s *Server) convExists(id int64) bool {
	if id <= 0 {
		return false
	}
	if _, err := s.st.Get(fmt.Sprint(id)); err != nil {
		return false
	}
	return true
}

// watchConv 找（或建）「观察」会话（钩子没绑会话时的收件箱）
func (s *Server) watchConv() (int64, error) {
	list, err := s.st.List()
	if err != nil {
		return 0, err
	}
	for _, c := range list {
		if c.Kind == "watch" {
			id := int64(0)
			fmt.Sscan(c.ID, &id)
			return id, nil
		}
	}
	c := &store.Conversation{Title: "观察", Kind: "watch", Persona: s.a.Profile().Persona}
	if err := s.st.Save(c); err != nil {
		return 0, err
	}
	id := int64(0)
	fmt.Sscan(c.ID, &id)
	return id, nil
}

// TriggerMux 是"只给本地进程"的触发端点。
//
// **故意不在 TCP 上**：触发 = 让 agent 带着 bash 跑一轮，而 18400 端口没有鉴权。
// 挂在 unix socket 上，权限就是文件权限（0600），浏览器、局域网、别的容器都够不着。
// cron / systemd timer / inotifywait / 你的 shell 都是本地进程，本来就该走这里。
func (s *Server) TriggerMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/trigger", s.handleTrigger)
	return mux
}

// POST /api/trigger  {"hook":"名字","data":{…}}  —— 仅 unix socket
func (s *Server) handleTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "只支持 POST"})
		return
	}
	var in struct {
		Hook string         `json:"hook"`
		Data map[string]any `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	if strings.TrimSpace(in.Hook) == "" {
		writeJSON(w, 400, map[string]string{"error": "需要 hook 名字"})
		return
	}
	if s.hk == nil {
		writeJSON(w, 503, map[string]string{"error": "触发器没启用"})
		return
	}
	// 触发是"发起一轮"：Trigger 内部异步叫醒，这里立刻返回
	msg, err := s.hk.Trigger(context.Background(), in.Hook, in.Data)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	logx.Info("trigger hook=%s data=%v -> %s", in.Hook, in.Data, msg)
	writeJSON(w, 200, map[string]any{"ok": true, "msg": msg})
}

// watchConvID 给 CLI/调试用
func (s *Server) WatchConvID() int64 {
	id, err := s.watchConv()
	if err != nil {
		return 0
	}
	return id
}
