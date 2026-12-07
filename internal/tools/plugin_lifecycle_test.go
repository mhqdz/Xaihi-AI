package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// F-13-1：脚本 fork 出孙进程时，超时后必须按期返回（不能等孙进程释放管道）。
func TestPluginTimeoutKillsGrandchildren(t *testing.T) {
	dir := t.TempDir()
	mf := `{"name":"gc","command":["bash","-c","sleep 30 & sleep 30"],"timeoutMs":300}`
	if err := os.WriteFile(filepath.Join(dir, "gc.json"), []byte(mf), 0o644); err != nil {
		t.Fatal(err)
	}
	specs, warns := LoadPlugins(dir)
	if len(warns) > 0 {
		t.Fatalf("插件加载有警告: %v", warns)
	}
	sp := specs["gc"]
	if sp == nil {
		t.Fatal("插件没加载出来")
	}
	t0 := time.Now()
	out, err := sp.Run(context.Background(), map[string]any{}, nil)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("插件调用出错: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("超时后应按期返回，实际等了 %v", elapsed)
	}
	if !strings.Contains(fmt.Sprint(out), "[timeout]") {
		t.Fatalf("应返回超时说明，得到 %v", out)
	}
}

const echoPlugin = `import sys, json
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    try:
        req = json.loads(line)
    except Exception:
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":-1,"error":{"code":-32700,"message":"parse"}})+"\n")
        sys.stdout.flush()
        continue
    i = req.get("id")
    m = req.get("method")
    if m == "initialize":
        res = {"ok": True}
    elif m == "tools/list":
        res = {"tools":[{"name":"echo","params":{"n":{"type":"string"},"blob":{"type":"string"}},"required":[]}]}
    elif m == "tools/call":
        a = (req.get("params") or {}).get("arguments") or {}
        res = {"content":[{"type":"text","text":"resp-%s-%d" % (a.get("n"), len(str(a.get("blob",""))))}]}
    else:
        sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":i,"error":{"code":-32601,"message":"no method"}})+"\n")
        sys.stdout.flush()
        continue
    sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":i,"result":res})+"\n")
    sys.stdout.flush()
`

const hangPlugin = `import sys, json, time
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    i = req.get("id")
    m = req.get("method")
    if m == "initialize":
        res = {"ok": True}
    elif m == "tools/list":
        res = {"tools":[{"name":"hang","params":{},"required":[]}]}
    elif m == "tools/call":
        time.sleep(3600)
        continue
    else:
        continue
    sys.stdout.write(json.dumps({"jsonrpc":"2.0","id":i,"result":res})+"\n")
    sys.stdout.flush()
`

func loadPersistent(t *testing.T, name, script string, timeoutMs int) (map[string]*Spec, string) {
	t.Helper()
	dir := t.TempDir()
	py := filepath.Join(dir, "plugin.py")
	if err := os.WriteFile(py, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mf, _ := json.Marshal(map[string]any{
		"name": name, "command": []string{"python3", py}, "timeoutMs": timeoutMs, "persistent": true,
	})
	path := filepath.Join(dir, name+".json")
	if err := os.WriteFile(path, mf, 0o644); err != nil {
		t.Fatal(err)
	}
	specs, warns := LoadPlugins(dir)
	if len(warns) > 0 {
		t.Fatalf("常驻插件加载有警告: %v", warns)
	}
	return specs, path
}

// F-13-2：并发 call 的帧不能交错（大参数 > PIPE_BUF），响应也不能错配。
func TestPersistentPluginConcurrentCalls(t *testing.T) {
	t.Cleanup(ShutdownPlugins)
	specs, _ := loadPersistent(t, "pp", echoPlugin, 10000)
	sp := specs["echo"]
	if sp == nil {
		t.Fatalf("常驻插件的工具没注册: %v", keysOf(specs))
	}
	const n = 20
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// 远大于 PIPE_BUF，逼出"大参数跨多次 write"的并发交错
			blob := strings.Repeat("x", 1<<20)
			out, err := sp.Run(context.Background(), map[string]any{"n": float64(i), "blob": blob}, nil)
			if err != nil {
				errs[i] = err
				return
			}
			want := fmt.Sprintf("resp-%d-%d", i, 1<<20)
			if !strings.Contains(fmt.Sprint(out), want) {
				errs[i] = fmt.Errorf("call %d 得到 %q，想要 %q", i, fmt.Sprint(out), want)
			}
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("并发调用 %d: %v", i, e)
		}
	}
}

// F-13-3：超时/失败要清掉 wait 表项，不能泄漏。
func TestPersistentPluginTimeoutCleansWait(t *testing.T) {
	t.Cleanup(ShutdownPlugins)
	specs, path := loadPersistent(t, "hp", hangPlugin, 300)
	sp := specs["hang"]
	if sp == nil {
		t.Fatalf("常驻插件的工具没注册: %v", keysOf(specs))
	}
	out, err := sp.Run(context.Background(), map[string]any{}, nil)
	if err != nil {
		t.Fatalf("超时应该作为工具结果返回，不是 error: %v", err)
	}
	if !strings.Contains(fmt.Sprint(out), "超时") {
		t.Fatalf("应返回超时说明，得到 %v", out)
	}

	pmu.Lock()
	p := procs[path]
	pmu.Unlock()
	if p == nil {
		t.Fatal("找不到常驻进程")
	}
	p.mu.Lock()
	n := len(p.wait)
	p.mu.Unlock()
	if n != 0 {
		t.Fatalf("超时后 wait 表泄漏了 %d 项", n)
	}
}

func keysOf(m map[string]*Spec) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
