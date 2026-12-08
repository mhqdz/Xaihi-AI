import React from 'react'
import DirtyActions from './DirtyActions'
import Card from './Card'

const fmtTime = (s) => {
  if (!s) return ''
  const d = new Date(s)
  if (isNaN(d)) return s
  const p2 = (n) => String(n).padStart(2, '0')
  return `${p2(d.getMonth() + 1)}-${p2(d.getDate())} ${p2(d.getHours())}:${p2(d.getMinutes())}`
}

// 一级卡：常规配置 + 模型列表 + 工具列表 + 任务
// 分组顺序：和 internal/toolmeta 的预置顺序一致；插件自造的分组排在后面
const GROUP_ORDER = ['会话', '知识', '视图', '人格', '持久化', '待办', '扩展']
function toolGroupsOf(list) {
  return [...new Set((list || []).map(t => t.category || '扩展'))].sort((a, b) => {
    const ia = GROUP_ORDER.indexOf(a), ib = GROUP_ORDER.indexOf(b)
    if (ia < 0 && ib < 0) return a.localeCompare(b, 'zh')
    if (ia < 0) return 1
    if (ib < 0) return -1
    return ia - ib
  })
}

export default function ListCard({ v, narrow, profiles, uiCfg, openConv, top }) {
  return (
    <Card kind="col-list" top={top} hdClass="list-hd" title="SETTINGS / PROFILES" closeTitle="退出设置"
      onClose={() => v.closeOne()} actions={<DirtyActions v={v} dirty={v.anyDirty} />}>
      <div className="card-bd">
        <div className="set-section">常规配置</div>
        <div className="set-card">
          <div className="item static">
            <span className="item-title">工具调用轮次上限</span>
            <button type="button" role="switch" aria-checked={!!v.settings.tool_rounds_enabled}
              aria-label="工具调用轮次上限"
              className={'tg' + (v.settings.tool_rounds_enabled ? ' on' : '')}
              onClick={() => v.setSettings({ ...v.settings, tool_rounds_enabled: !v.settings.tool_rounds_enabled })}><b /></button>
          </div>
          <div className="set-meta">开启该项以避免工具循环调用</div>
          {v.settings.tool_rounds_enabled ? (
            <label className="field" style={{ marginTop: '.5rem' }}><span>轮次上限</span>
              <input type="number" min="1" max="1000" value={v.settings.tool_rounds || 8}
                onChange={e => v.setSettings({ ...v.settings, tool_rounds: Number(e.target.value) || 8 })} /></label>
          ) : null}
        </div>

        <div className="set-card">
          <div className="item static">
            <span className="item-title">默认 system 提示词</span>
          </div>
          <div className="set-meta">所有 profile 共用；profile 自己的 system 会追加在后面。程序首次启动时使用内置版本，保存后写入 ~/.data/xaihi/system-prompt.md。</div>
          <textarea className="ui-quips system-prompt-editor" aria-label="默认 system 提示词"
            value={v.globalSystem || ''} onChange={e => v.setGlobalSystem(e.target.value)} />
          <div className="item static">
            <span className="set-meta">{(v.globalSystem || '').length} 字</span>
            <button className="btn" disabled={!v.globalSystemDirty} onClick={v.saveGlobalSystem}>保存默认提示词</button>
          </div>
        </div>

        <div className="set-card">
          <div className="item static">
            <span className="item-title">自动归档</span>
            <button type="button" role="switch" aria-checked={!!v.settings.auto_archive_enabled}
              aria-label="自动归档"
              className={'tg' + (v.settings.auto_archive_enabled ? ' on' : '')}
              onClick={() => v.setSettings({ ...v.settings, auto_archive_enabled: !v.settings.auto_archive_enabled })}><b /></button>
          </div>
          <div className="set-meta">超过设定天数没有活动的会话自动归档</div>
          {v.settings.auto_archive_enabled ? (
            <label className="field" style={{ marginTop: '.5rem' }}><span>未活跃天数</span>
              <input type="number" min="1" max="3650" value={v.settings.auto_archive_days || 7}
                onChange={e => v.setSettings({ ...v.settings, auto_archive_days: Number(e.target.value) || 7 })} /></label>
          ) : null}
        </div>

        <div className="set-card">
          <div className="item static">
            <span className="item-title">界面 · 运行中提示</span>
          </div>
          <div className="set-meta">运行中状态栏轮播的句子，一行一条；存在本机 localStorage（不进后端）</div>
          {/* 标题已在上面那行 item-title 里，这里不再重复一遍；
              用 aria-label 让读屏同样能认出这是什么 */}
          <textarea className="ui-quips" aria-label="运行中提示" key={uiCfg ? 'cfg' : 'none'} defaultValue={(() => { try { const a = JSON.parse(localStorage.getItem('ui.quips') || '[]'); const list = (Array.isArray(a) && a.length) ? a : (uiCfg?.quips || []); return list.join('\n') } catch { return (uiCfg?.quips || []).join('\n') } })()}
            onChange={e => { const arr = e.target.value.split('\n').map(x => x.trim()).filter(Boolean); try { localStorage.setItem('ui.quips', JSON.stringify(arr)) } catch {} }} />
          <div className="set-meta">改完刷新页面生效；留空则回到 ui.json 的默认值</div>
        </div>

        <div className="set-card">
          <div className="item static">
            <span className="item-title">截图清理</span>
            <button type="button" role="switch" aria-checked={!!v.settings.shots_auto_clean}
              aria-label="截图自动清理"
              className={'tg' + (v.settings.shots_auto_clean ? ' on' : '')}
              onClick={() => v.setSettings({ ...v.settings, shots_auto_clean: !v.settings.shots_auto_clean })}><b /></button>
          </div>
          <div className="set-meta">超过保留天数的截图文件自动删除（数据库里的消息不受影响）</div>
          {v.settings.shots_auto_clean ? (
            <label className="field" style={{ marginTop: '.5rem' }}><span>保留天数</span>
              <input type="number" min="1" max="3650" value={v.settings.shots_keep_days || 7}
                onChange={e => v.setSettings({ ...v.settings, shots_keep_days: Number(e.target.value) || 7 })} /></label>
          ) : null}
          <div className="item static" style={{ marginTop: '.4rem' }}>
            <span className="item-desc" style={{ margin: 0 }}>{v.shotInfo || '—'}</span>
            <button type="button" className="btn" onClick={v.cleanShots}>立即清理</button>
          </div>
        </div>

        {/* 接口：地址和凭据归这里管，模型只挑用哪个。关系同"工具 → 模型" */}
        <div className="set-section">接口</div>
        <div className="set-card">
          {!v.endpoints || v.endpoints.length === 0 ? (
            <div className="set-meta">还没有接口。先建一个，模型才有地方连</div>
          ) : v.endpoints.map(e => (
            <div className="item col" key={e.name} onClick={() => v.pickEndpoint(e)}>
              <b className="item-title">{e.name}</b>
              <span className="item-desc">{e.base_url}</span>
            </div>
          ))}
          <div className="item item-new" onClick={v.newEndpoint}>＋ 新建接口</div>
        </div>

        <div className="set-section">模型配置</div>
        <div className="set-card">
          {profiles.map(pr => (
            <div className={'item col' + (v.editP && v.editP.name === pr.name ? ' on' : '')} key={pr.name}
              onClick={() => v.openProfile(pr)}>
              <b className="item-title">{pr.name}</b>
              <span className="item-desc">
                {pr.model ? pr.model + (pr.endpoint ? ' · ' + pr.endpoint : '') : '（未设置模型）'}
              </span>
            </div>
          ))}
          <div className="item item-new" onClick={v.newProfile}>＋ 新建 profile</div>
        </div>

        <div className="set-section">工具配置</div>
        {/* 加载失败被跳过的插件：不给提示的话，界面上只表现为"它不见了" */}
        {(v.toolIssues || []).length ? (
          <div className="tool-issue">
            <div className="tool-issue-t">以下插件没有加载成功</div>
            {v.toolIssues.map((m, i) => <div key={i} className="tool-issue-r">{m}</div>)}
          </div>
        ) : null}
        <div className="set-card">
          {/* 按分组显示小标题：一是让"有哪些分组"对做插件的人可见（不用猜），
              二是同一组的工具排在一起，比一长串按名字排更好找。 */}
          {toolGroupsOf(v.toolList).map(g => (
            <React.Fragment key={g}>
              <div className="tool-group-title">{g}</div>
              {v.toolList.filter(t => (t.category || '扩展') === g)
                .sort((a, b) => a.name.localeCompare(b.name))
                .map(t => (
                  <div className="item" key={t.name} title={t.path || '内置工具（在程序内指定）'}
                    onClick={() => v.pickTool(t)}>
                    <b className="item-title">{t.name}
                      {/* 两种来源都标：只给内置标，等于让"外置"靠这一行的缺失来表达 */}
                      <span className={'src-tag ' + (t.source === 'plugin' ? 'plugin' : 'builtin')}>
                        {t.source === 'plugin' ? '外置' : '内置'}
                      </span>
                    </b>
                    <span className="item-desc">{t.description}</span>
                  </div>
                ))}
            </React.Fragment>
          ))}
          <div className="item item-new" onClick={v.newPlugin}>＋ 新建插件</div>

          <div className="set-section">任务{v.taskActive ? '（' + v.taskActive + ' 个在跑）' : ''}</div>
          <div className="set-card">
            {v.tasks.length === 0 ? (
              <div className="set-meta">还没有任务{v.recipes.length ? '（可用配方：' + v.recipes.join('、') + '）' : '（未注册配方）'}</div>
            ) : v.tasks.map(t => (
              <div className="item col" key={t.id} onClick={() => v.pickTask(t)}>
                <b className="item-title">#{t.id} {t.kind}
                  <span className={'src-tag ' + (t.status === 'done' ? 'builtin' : 'plugin')}>{t.status}</span>
                </b>
                <span className="item-desc">{t.child_conv ? '子会话 ↳#' + t.child_conv + ' · ' : ''}{t.error || fmtTime(t.created_at)}</span>
              </div>
            ))}
            {v.taskDetail ? (
              <div className="item static" style={{ display: 'block' }}>
                {(v.taskDetail.steps || []).map(s => (
                  <div key={s.seq} className="task-step">
                    <span className={'ts-dot ' + s.status} />
                    <span className="ts-cmd">{s.cmd || s.name}</span>
                    <span className="ts-meta">{s.exit_code ? 'exit ' + s.exit_code : ''} {s.ms}ms</span>
                    {s.output ? <pre className="ts-out">{s.output.slice(0, 300)}</pre> : null}
                  </div>
                ))}
                {v.taskDetail.task && v.taskDetail.task.child_conv ? (
                  <button className="btn" style={{ marginRight: '.4rem' }}
                    onClick={() => { openConv(String(v.taskDetail.task.child_conv)); v.setShowSet(false) }}>
                    打开子会话 No.{String(v.taskDetail.task.child_conv).padStart(4, '0')}</button>
                ) : null}
                {v.taskDetail.task && v.taskDetail.task.status === 'interrupted' ? (
                  <button className="btn" onClick={async () => {
                    await fetch('/api/tasks/' + v.taskDetail.task.id + '/restore', { method: 'POST' })
                    v.setTaskDetail(null); v.loadTasks()
                  }}>执行收尾</button>
                ) : null}
              </div>
            ) : null}
          </div>
        </div>
      </div>
    </Card>
  )
}
