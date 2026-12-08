package hook

// 存储层：钩子进 xaihi.db 的 hooks 表。
//
// 此前定义放目录散文件（hooks/*.json），有两处已被实践证伪：
//   - "每笔改动都在 git diff 里" —— 数据目录根本不是 git 仓库；
//   - agent 可以用 bash 绕过工具手写 —— 2026-12 的事故正是这么发生的：
//     从旧钩子抄模板，连一个已删除的 conv_id 一起抄了进去。
//
// 所以定义入库，文件不再维护。旧文件的导入是启动时一次性的（migrateFiles），
// 导入完挪到 hooks.imported/ 留档，之后 Load 不再看目录。

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const ddl = `
CREATE TABLE IF NOT EXISTS hooks(
  name            TEXT PRIMARY KEY,
  mode            TEXT NOT NULL DEFAULT 'speak',
  prompt          TEXT NOT NULL DEFAULT '',
  conv_id         INTEGER NOT NULL DEFAULT 0,
  quota           INTEGER NOT NULL DEFAULT 0,
  cooldown        INTEGER NOT NULL DEFAULT 0,
  class           TEXT NOT NULL DEFAULT 'transient',
  once            INTEGER NOT NULL DEFAULT 0,
  max_uses        INTEGER NOT NULL DEFAULT 0,
  ttl_h           INTEGER NOT NULL DEFAULT 0,
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL,
  expires_at      TEXT NOT NULL DEFAULT '',
  fired_at        TEXT NOT NULL DEFAULT '',
  fired_day       TEXT NOT NULL DEFAULT '',
  fired_day_count INTEGER NOT NULL DEFAULT 0,
  fired_count     INTEGER NOT NULL DEFAULT 0,
  status          TEXT NOT NULL DEFAULT 'active',
  created_by      TEXT NOT NULL DEFAULT 'tool');
`

// 类别：standing = 常驻（外部脚本长期按名字引用，无 TTL）；
// transient = agent 给自己排的唤醒（默认 once + 48h）。
const (
	ClassStanding  = "standing"
	ClassTransient = "transient"
)

// 状态：active / archived（触发完成）/ expired（到期未触发，链路可能断了）
const (
	StatusActive   = "active"
	StatusArchived = "archived"
	StatusExpired  = "expired"
)

// DefaultTTLH：transient 钩子不显式给 ttl 时的寿命
const DefaultTTLH = 48

// backend 持有钩子表的唯一连接。写入极低频（注册/触发计数），单连接足够。
type backend struct {
	db *sql.DB
}

func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // 单连接足够：钩子表写入极低频，还能避免多连接抢写
	if _, err := db.Exec(ddl); err != nil {
		db.Close()
		return nil, fmt.Errorf("建 hooks 表: %w", err)
	}
	// 老库补列：CREATE TABLE IF NOT EXISTS 不会给已有表加列。
	// duplicate column 是预期内的（新库建表时已经带了），忽略。
	if _, err := db.Exec(`ALTER TABLE hooks ADD COLUMN max_uses INTEGER NOT NULL DEFAULT 0`); err != nil && !noSuchTable(err) {
		if !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("补 max_uses 列: %w", err)
		}
	}
	if _, err := db.Exec(`ALTER TABLE hooks ADD COLUMN ttl_h INTEGER NOT NULL DEFAULT 0`); err != nil &&
		!noSuchTable(err) && !strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("补 ttl_h 列: %w", err)
	}
	// once=1 的老数据迁成 max_uses=1（新模型只认 max_uses）
	if _, err := db.Exec(`UPDATE hooks SET max_uses=1 WHERE once=1 AND max_uses=0`); err != nil && !noSuchTable(err) {
		logCheck("迁移 once→max_uses", err)
	}
	return db, nil
}

func now() string { return time.Now().Format(time.RFC3339) }

const hookCols = `name,mode,prompt,conv_id,quota,cooldown,class,once,max_uses,ttl_h,created_at,updated_at,expires_at,fired_at,fired_day,fired_day_count,fired_count,status,created_by`

func scanDef(row interface{ Scan(...any) error }) (Def, error) {
	var d Def
	err := row.Scan(&d.Name, &d.Mode, &d.Prompt, &d.ConvID, &d.QuotaPerDay, &d.CooldownS,
		&d.Class, &d.Once, &d.MaxUses, &d.TTLH, &d.CreatedAt, &d.UpdatedAt, &d.ExpiresAt,
		&d.FiredAt, &d.FiredDay, &d.FiredDayCount, &d.FiredCount, &d.Status, &d.CreatedBy)
	return d, err
}

// insert / update 合一：name 是主键，存在即覆盖（保留生命周期字段由调用方带全）。
func (b *backend) upsert(d Def) error {
	if d.CreatedAt == "" {
		d.CreatedAt = now()
	}
	d.UpdatedAt = now()
	_, err := b.db.Exec(`INSERT INTO hooks(`+hookCols+`) VALUES(`+placeholders(19)+`)`,
		d.Name, d.Mode, d.Prompt, d.ConvID, d.QuotaPerDay, d.CooldownS,
		d.ClassOr(), boolInt(d.Once || d.MaxUses == 1), d.MaxUses, d.TTLH, d.CreatedAt, d.UpdatedAt, d.expiresAt(),
		d.FiredAt, d.FiredDay, d.FiredDayCount, d.FiredCount, d.status(), d.CreatedBy)
	return err
}

func (b *backend) get(name string) (Def, bool, error) {
	row := b.db.QueryRow(`SELECT `+hookCols+` FROM hooks WHERE name=?`, name)
	d, err := scanDef(row)
	if err == sql.ErrNoRows {
		return Def{}, false, nil
	}
	if err != nil {
		return Def{}, false, err
	}
	return d, true, nil
}

func (b *backend) list() ([]Def, error) {
	rows, err := b.db.Query(`SELECT ` + hookCols + ` FROM hooks WHERE status='active' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Def
	for rows.Next() {
		d, err := scanDef(rows)
		if err != nil {
			continue
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (b *backend) remove(name string) error {
	r, err := b.db.Exec(`DELETE FROM hooks WHERE name=?`, name)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return fmt.Errorf("没有这个钩子：%s", name)
	}
	return nil
}

// bumpFired：**先查配额再扣**，越界直接拒绝且不计数。
// （之前"先加后查"会让被拒绝的那次也吃掉额度。）
// 返回 (今天已用, 是否放行)。
func (b *backend) bumpFired(name string, quota int) (int, bool, error) {
	// 返回的是"今天的第几次"；累计次数在 d.FiredCount，调用方需要时另取
	d, ok, err := b.get(name)
	if err != nil || !ok {
		return 0, false, err
	}
	today := time.Now().Format("2006-01-02")
	used := d.FiredDayCount
	if d.FiredDay != today {
		used = 0
	}
	if used >= d.quota() {
		return used, false, nil
	}
	used++
	if _, err := b.db.Exec(`UPDATE hooks SET fired_day=?, fired_day_count=?, fired_count=fired_count+1, fired_at=?, updated_at=? WHERE name=?`,
		today, used, now(), now(), name); err != nil {
		return 0, false, err
	}
	return used, true, nil
}

// setStatus：once 触发完成 → archived；TTL 到期 → expired。
func (b *backend) setStatus(name, status string) error {
	_, err := b.db.Exec(`UPDATE hooks SET status=?, updated_at=? WHERE name=?`, status, now(), name)
	return err
}

// convExists：钩子绑定的会话还活着吗（引用校验，防"绑到已删会话"再静默回落）。
func (b *backend) convExists(id int64) bool {
	if id <= 0 {
		return false
	}
	var one int
	return b.db.QueryRow(`SELECT 1 FROM conversations WHERE id=?`, id).Scan(&one) == nil
}

// version：表的变更信号（updated_at 最大值 + 行数），Watch 轮询用。
func (b *backend) version() string {
	var v string
	logCheck("读钩子版本", b.db.QueryRow(`SELECT COALESCE(MAX(updated_at),'') || ':' || COUNT(*) FROM hooks`).Scan(&v))
	return v
}

// sweepDB：生命周期清理 + 顺手清别的表里的垃圾。
// 返回"到期未触发"的钩子名（调用方去提醒：链路可能断了）。
func (b *backend) sweepDB() (expired []string, err error) {
	n := now()
	// transient 触发完成 → archived
	if _, e := b.db.Exec(`UPDATE hooks SET status=?, updated_at=? WHERE status='active' AND once=1 AND fired_count>0`, StatusArchived, n); e != nil {
		return nil, e
	}
	// 到期未触发 → expired（这就是"注册了却从没响过"的显性化）
	rows, e := b.db.Query(`SELECT name FROM hooks WHERE status='active' AND class='transient' AND expires_at!='' AND expires_at<?`, n)
	if e != nil {
		return nil, e
	}
	var dead []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			dead = append(dead, name)
		}
	}
	rows.Close()
	for _, name := range dead {
		if _, e := b.db.Exec(`UPDATE hooks SET status=?, updated_at=? WHERE name=?`, StatusExpired, n, name); e != nil {
			return nil, e
		}
	}
	// task_steps 的孤儿：任务没了步骤还在（实测 645 条）。
	// 表不存在（测试库/旧库）就跳过 —— 清扫不该因为别的表缺席而失败。
	if _, e := b.db.Exec(`DELETE FROM task_steps WHERE task_id NOT IN (SELECT id FROM tasks)`); e != nil && !noSuchTable(e) {
		return expired, fmt.Errorf("task_steps 孤儿清理: %w", e)
	}
	// outbox 已投递的留 7 天
	if _, e := b.db.Exec(`DELETE FROM outbox WHERE status='delivered' AND delivered_at!='' AND delivered_at<?`,
		time.Now().AddDate(0, 0, -7).Format(time.RFC3339)); e != nil && !noSuchTable(e) {
		return expired, fmt.Errorf("outbox 清理: %w", e)
	}
	return dead, nil
}

// noSuchTable：SQLite 的"表不存在"（modernc 驱动的报错文案）。
func noSuchTable(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "no such table")
}

// ---------- 旧文件迁移（一次性） ----------

// migrateFiles：把旧 hooks/*.json 导入表。全部按 standing 收编（保持迁移前
// "没有 TTL、一直活着"的行为），来源标 migrated。绑定会话已不存在的，
// conv_id 清零并记一条警告 —— 上次事故（绑到已删的 1445）在这里被显性化。
// 完成后旧文件挪到 <dir>.imported/ 留档。
func (b *backend) migrateFiles(dir string) (imported int, warns []string) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return 0, nil // 没有目录 = 全新安装
	}
	var names []string
	for _, de := range des {
		if !de.IsDir() && filepath.Ext(de.Name()) == ".json" {
			names = append(names, de.Name())
		}
	}
	if len(names) == 0 {
		return 0, nil
	}
	n := 0
	var done []string
	for _, fn := range names {
		raw, err := os.ReadFile(filepath.Join(dir, fn))
		if err != nil {
			warns = append(warns, fn+": "+err.Error())
			continue
		}
		d, err := unmarshalDef(raw)
		if err != nil {
			warns = append(warns, fn+": "+err.Error())
			continue
		}
		d.Class, d.CreatedBy, d.CreatedAt = ClassStanding, "migrated", now()
		if d.ConvID > 0 && !b.convExists(d.ConvID) {
			warns = append(warns, fmt.Sprintf("%s: 绑定的会话 %d 已不存在，改回收件箱", d.Name, d.ConvID))
			d.ConvID = 0
		}
		if err := b.upsert(d); err != nil {
			warns = append(warns, fn+": "+err.Error())
			continue
		}
		done = append(done, fn)
		n++
	}
	if n > 0 {
		dest := dir + ".imported"
		if err := os.MkdirAll(dest, 0o755); err == nil {
			for _, fn := range done {
				logCheck("迁移钩子文件", os.Rename(filepath.Join(dir, fn), filepath.Join(dest, fn)))
			}
		}
	}
	sort.Strings(warns)
	return n, warns
}

func unmarshalDef(raw []byte) (Def, error) {
	var d Def
	if err := jsonUnmarshal(raw, &d); err != nil {
		return d, err
	}
	if err := Validate(d); err != nil {
		return d, err
	}
	return d, nil
}
