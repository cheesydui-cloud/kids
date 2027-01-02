import { useState, useEffect, useCallback } from 'react'
import { api } from '../lib/api'
import { Badge, Loading, useConfirm } from './ui'
import { useToast } from './Layout'
import { ScoreChip, ViaPathEditor, REASON_META, RESULT_META, fmtClock, fmtDateTime, gradeMeta } from './lineGroupUi'

// LineGroupDrawer is the group management sheet (design §8.2): mode toggle,
// candidate list with scores, manual switch / pin / retest, switch history
// and group dissolution. It is used by the topology page (both sides) and
// the admin rule detail page. All mutations go through the same backend
// prechecks the engine uses; the drawer only renders what the API returns.
export function LineGroupDrawer({ groupId, admin, nodes, onClose, onChanged }) {
  const base = admin ? '/line-groups' : '/my/line-groups'
  const toast = useToast()
  const confirm = useConfirm()
  const [group, setGroup] = useState(null)
  const [log, setLog] = useState([])
  const [logError, setLogError] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState('')
  const [newVia, setNewVia] = useState([])
  const [showAdd, setShowAdd] = useState(false)

  const load = useCallback(() => {
    if (!groupId) return
    api.get(`${base}/${groupId}`).then(d => { setGroup(d.group); setError('') }).catch(e => setError(e.message))
    api.get(`${base}/${groupId}/switch-log?limit=30`).then(d => { setLog(d.entries || []); setLogError('') }).catch(e => setLogError(e.message || '加载失败'))
  }, [groupId, base])

  useEffect(() => { load() }, [load])

  if (!groupId) return null

  const act = async (key, fn, okMsg) => {
    setBusy(key)
    try {
      const res = await fn()
      if (res && res.group) setGroup(res.group)
      else load()
      if (okMsg) toast(okMsg)
      if (onChanged) onChanged()
    } catch (e) {
      toast(e.message || '操作失败')
    } finally {
      setBusy('')
    }
  }

  const setMode = (mode) => act('mode', () => api.post(`${base}/${group.id}/update`, { mode }),
    mode === 'auto' ? '已切换为自动模式' : '已锁定当前链')

  const chainLabelOf = (chain) => {
    const idx = group.chains.findIndex(c => c.id === chain.id)
    return `${idx + 1}`
  }

  const switchTo = async (chain) => {
    if (!(await confirm({
      title: '切换线路',
      message: `确定把「${group.rule_name}」切换到候选 ${chainLabelOf(chain)} 吗？切换会立即重新下发该规则。`,
      confirmText: '切换',
    }))) return
    act('switch', () => api.post(`${base}/${group.id}/switch`, { chain_id: chain.id }), '切换已执行')
  }

  const removeChain = async (chain) => {
    if (!(await confirm({
      title: '删除候选链',
      message: `确定删除候选 ${chainLabelOf(chain)}（${chain.label}）吗？`,
      confirmText: '删除',
      danger: true,
    }))) return
    act('delchain', () => api.del(`${base}/${group.id}/chains/${chain.id}`), '候选已删除')
  }

  const addChain = () => act('addchain', async () => {
    const res = await api.post(`${base}/${group.id}/chains`, { via_node_ids: newVia })
    setNewVia([])
    setShowAdd(false)
    return res
  }, '候选已添加')

  const dissolve = async () => {
    if (!(await confirm({
      title: '解散线路组',
      message: '解散后规则保留当前链不变，自动切换与候选列表将全部删除。确定解散吗？',
      confirmText: '解散',
      danger: true,
    }))) return
    try {
      await api.del(`${base}/${group.id}`)
      toast('线路组已解散')
      if (onChanged) onChanged()
      onClose()
    } catch (e) {
      toast(e.message || '解散失败')
    }
  }

  const active = group?.chains.find(c => c.is_active)

  return (
    <div className="fixed inset-0 z-50">
      <div className="absolute inset-0 bg-black/45" onClick={onClose} />
      <aside className="absolute right-0 top-0 h-full w-full sm:w-[460px] bg-surface border-l-[1.5px] border-line shadow-xl flex flex-col">
        <div className="flex items-start justify-between px-5 py-4 border-b border-line-soft">
          <div>
            <div className="text-[16px] font-bold text-ink">线路组{group ? ` · ${group.name || group.rule_name}` : ''}</div>
            {group && (
              <div className="text-xs text-ink-mut mt-1">
                规则：{group.rule_name} · 入口 {group.entry_name || `#${group.entry_node_id}`} · 出口 {group.exit}（组内固定）
              </div>
            )}
          </div>
          <button onClick={onClose} className="btn-secondary text-xs" aria-label="关闭">✕</button>
        </div>

        <div className="flex-1 overflow-y-auto px-5 py-4">
          {error && <div className="text-sm text-rose-500 mb-3">{error}</div>}
          {!group && !error && <Loading />}
          {group && (
            <>
              {group.drift && (
                <div className="border-[1.5px] border-amber-500/60 rounded-xl px-3.5 py-3 mb-4 text-[13px] text-ink-soft">
                  这条链已被手动修改过，和线路组的当前候选对不上，自动切换已暂停。
                  <div className="mt-2">
                    <button className="btn-secondary text-xs" disabled={busy === 'adopt'}
                      onClick={() => act('adopt', () => api.post(`${base}/${group.id}/adopt`), '已采纳当前链为基准')}>
                      采纳当前链为基准
                    </button>
                  </div>
                </div>
              )}

              <div className="text-[13px] font-bold text-ink-mut mb-2">模式</div>
              <div className="flex items-center gap-3 mb-5">
                <div className="inline-flex rounded-full border-[1.5px] border-line p-0.5">
                  {['auto', 'pinned'].map(m => (
                    <button key={m}
                      className={`px-3.5 py-1 rounded-full text-[13px] font-semibold border ${group.mode === m ? 'text-[color:var(--brand-from)] border-[color:var(--brand-from)]' : 'text-ink-mut border-transparent'}`}
                      style={group.mode === m ? { background: 'rgba(208,138,98,.12)' } : undefined}
                      onClick={() => group.mode !== m && setMode(m)} disabled={busy === 'mode'}>
                      {m === 'auto' ? '自动' : '锁定'}
                    </button>
                  ))}
                </div>
                <span className="text-xs text-ink-mut">{group.mode === 'auto' ? '自动模式下按质量分切换，带防抖' : '锁定后不自动切换，可手动指定'}</span>
              </div>

              <div className="text-[13px] font-bold text-ink-mut mb-2">当前生效</div>
              <div className="border-[1.5px] border-line-soft rounded-xl px-3.5 py-3 mb-5 text-[13.5px] text-ink-soft">
                {active ? (
                  <>
                    候选 {group.chains.findIndex(c => c.id === active.id) + 1} · {active.label}
                    <span className="ml-2"><ScoreChip score={active.score} grade={active.grade} coarse={active.coarse} /></span>
                    <br />
                    <span className="text-ink-mut text-xs">
                      最近切换 {group.last_switch_at ? fmtClock(group.last_switch_at) : '暂无'}
                      {group.rate_full && <span className="ml-2 text-amber-500 font-semibold">跑满限速</span>}
                    </span>
                    {group.suppress_reason && (
                      <><br /><span className="text-xs text-amber-500">{group.suppress_reason}</span></>
                    )}
                  </>
                ) : '—'}
              </div>

              <div className="text-[13px] font-bold text-ink-mut mb-2">候选链（{group.chains.length}）</div>
              <div className="space-y-2.5 mb-3">
                {group.chains.map((c, i) => (
                  <div key={c.id} className={`border-[1.5px] rounded-xl px-3.5 py-3 ${c.is_active ? 'border-[color:var(--brand-from)]' : 'border-line-soft'}`}>
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="text-[13.5px] font-semibold text-ink">候选 {i + 1}</span>
                      <ScoreChip score={c.score} grade={c.grade} coarse={c.coarse} />
                      {c.is_active && <Badge color="blue">生效中</Badge>}
                      {!c.feasible && <Badge color="red" title={c.block_reason || ''}>不可行</Badge>}
                      <span className="flex-1" />
                      {!c.is_active && (
                        <>
                          <button className="btn-secondary text-xs" disabled={busy === 'switch' || !c.feasible}
                            title={!c.feasible ? (c.block_reason || '不可行') : ''}
                            onClick={() => switchTo(c)}>切换到此链</button>
                          <button className="btn-secondary text-xs !text-rose-500" disabled={busy === 'delchain'}
                            onClick={() => removeChain(c)}>删除</button>
                        </>
                      )}
                    </div>
                    <div className="text-xs text-ink-mut mt-1.5 break-all">{c.label}</div>
                    {!c.feasible && c.block_reason && (
                      <div className="text-xs text-rose-500 mt-1">{c.block_reason}</div>
                    )}
                    {c.segments && c.segments.length > 0 && (
                      <div className="text-xs text-ink-mut mt-1.5">
                        {c.segments.map((sg, j) => (
                          <span key={j} className="mr-2.5">
                            段{j + 1} {sg.measured ? `${Math.round(sg.ewma_ms)}ms` : sg.known ? gradeMeta(sg.grade).label : '未测'}
                          </span>
                        ))}
                      </div>
                    )}
                  </div>
                ))}
              </div>

              {showAdd ? (
                <div className="border-[1.5px] border-dashed border-line rounded-xl px-3.5 py-3 mb-5">
                  <div className="text-[13px] font-semibold text-ink mb-2">新候选的中转路径</div>
                  <ViaPathEditor value={newVia} onChange={setNewVia} nodes={nodes || []} entryNodeId={group.entry_node_id} />
                  <div className="flex gap-2 mt-3">
                    <button className="btn-primary text-xs" disabled={busy === 'addchain'} onClick={addChain}>添加候选</button>
                    <button className="btn-secondary text-xs" onClick={() => { setShowAdd(false); setNewVia([]) }}>取消</button>
                  </div>
                </div>
              ) : (
                <button className="btn-secondary text-[13px] w-full mb-5" onClick={() => setShowAdd(true)}>＋ 添加候选</button>
              )}

              <div className="mb-5">
                <button className="btn-primary text-[13px]" disabled={busy === 'retest'}
                  onClick={() => act('retest', () => api.post(`${base}/${group.id}/retest`), '重测完成')}>
                  {busy === 'retest' ? '重测中…' : '立即重测'}
                </button>
                <span className="text-xs text-ink-mut ml-2.5">每组每分钟最多一次</span>
              </div>

              <div className="text-[13px] font-bold text-ink-mut mb-2">切换历史</div>
              <div className="mb-5">
                {logError
                  ? <div className="text-[13px] text-rose-500">切换历史加载失败：{logError}</div>
                  : log.length === 0 && <div className="text-[13px] text-ink-mut">暂无切换记录</div>}
                {log.map(e => {
                  const reason = REASON_META[e.reason] || { label: e.reason, color: 'gray' }
                  const result = RESULT_META[e.result] || { label: e.result, color: 'gray' }
                  return (
                    <div key={e.id} className="py-2 border-b border-line-soft last:border-0">
                      <div className="flex items-center gap-2 flex-wrap text-[13px]">
                        <span className="text-ink-mut">{fmtDateTime(e.at)}</span>
                        <Badge color={reason.color}>{reason.label}</Badge>
                        <Badge color={result.color}>{result.label}</Badge>
                      </div>
                      <div className="text-xs text-ink-soft mt-1 break-all">{e.from_label} → {e.to_label}</div>
                      {e.detail && <div className="text-xs text-ink-mut mt-0.5">{e.detail}</div>}
                    </div>
                  )
                })}
              </div>

              <div className="border-t border-line-soft pt-4">
                <button className="btn-secondary text-[13px] !text-rose-500" onClick={dissolve}>解散线路组</button>
                <div className="text-xs text-ink-mut mt-3 leading-relaxed">
                  候选链分数来自段级探测的趋势口径：含未部署段的候选标「粗评」，只能被硬切换或手动选中，不能被质量切换选中；逐跳即时实测请在拓扑页点链查看。
                </div>
              </div>
            </>
          )}
        </div>
      </aside>
    </div>
  )
}

// GroupCreateModal builds a line group for one rule. The rule's current
// chain is locked in as the first candidate (it becomes the active one);
// the operator adds at least one more candidate.
export function GroupCreateModal({ open, rule, admin, nodes, onClose, onCreated }) {
  const base = admin ? '/line-groups' : '/my/line-groups'
  const toast = useToast()
  const [name, setName] = useState('')
  const [candidates, setCandidates] = useState([[]])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    if (open) {
      setName('')
      setCandidates([[]])
      setError('')
    }
  }, [open ])

  if (!open || !rule) return null

  const currentVias = rule.via_node_ids || []
  const nodeName = (id) => (nodes || []).find(n => n.id === id)?.name || `#${id}`

  const submit = async () => {
    const chains = [[...currentVias], ...candidates]
    const keys = new Set(chains.map(c => c.join(',')))
    if (keys.size !== chains.length) {
      setError('候选链有重复（当前链已自动包含，不要再加一条一样的）')
      return
    }
    setBusy(true)
    setError('')
    try {
      const res = await api.post(base, { rule_id: rule.id, name: name.trim(), chains })
      toast('线路组已创建')
      if (onCreated) onCreated(res.group)
      onClose()
    } catch (e) {
      setError(e.message || '创建失败')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center p-4">
      <div className="absolute inset-0 bg-black/45" onClick={onClose} />
      <div className="relative bg-surface border-[1.5px] border-line rounded-2xl w-full max-w-[560px] max-h-[88vh] overflow-y-auto shadow-xl">
        <div className="px-5 py-4 border-b border-line-soft flex items-start justify-between">
          <div>
            <div className="text-[16px] font-bold text-ink">创建线路组</div>
            <div className="text-xs text-ink-mut mt-1">规则：{rule.name} · 出口固定为 {rule.exit_host}:{rule.exit_port}</div>
          </div>
          <button onClick={onClose} className="btn-secondary text-xs" aria-label="关闭">✕</button>
        </div>
        <div className="px-5 py-4">
          <div className="flex items-center gap-3 mb-4">
            <label className="w-[70px] text-[13.5px] text-ink-soft flex-none">组名</label>
            <input className="input-field flex-1" placeholder="可留空，默认用规则名" value={name} onChange={e => setName(e.target.value)} />
          </div>

          <div className="border-[1.5px] border-[color:var(--brand-from)] rounded-xl px-3.5 py-3 mb-3">
            <div className="text-[13.5px] font-semibold text-ink">候选 1（当前链，创建后生效）</div>
            <div className="text-xs text-ink-mut mt-1">
              {currentVias.length === 0 ? '入口直达出口' : currentVias.map(nodeName).join(' → ')}
            </div>
          </div>

          {candidates.map((via, i) => (
            <div key={i} className="border-[1.5px] border-line-soft rounded-xl px-3.5 py-3 mb-3">
              <div className="flex items-center justify-between mb-2">
                <span className="text-[13.5px] font-semibold text-ink">候选 {i + 2}</span>
                {candidates.length > 1 && (
                  <button className="btn-secondary text-xs !text-rose-500"
                    onClick={() => setCandidates(candidates.filter((_, j) => j !== i))}>移除</button>
                )}
              </div>
              <ViaPathEditor value={via} nodes={nodes || []} entryNodeId={rule.node_id}
                onChange={(v) => setCandidates(candidates.map((c, j) => (j === i ? v : c)))} />
            </div>
          ))}
          <button className="btn-secondary text-[13px] w-full mb-4"
            onClick={() => setCandidates([...candidates, []])}>＋ 再加一条候选</button>

          {error && <div className="text-sm text-rose-500 mb-3">{error}</div>}
          <div className="flex gap-3 justify-end">
            <button className="btn-secondary" onClick={onClose}>取消</button>
            <button className="btn-primary" disabled={busy} onClick={submit}>{busy ? '创建中…' : '创建线路组'}</button>
          </div>
          <div className="text-xs text-ink-mut mt-3 leading-relaxed">
            创建后默认自动模式；全局自动切换总开关在系统设置里，关着时只采样与手动切换可用。
          </div>
        </div>
      </div>
    </div>
  )
}
