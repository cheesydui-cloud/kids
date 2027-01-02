import { useState, useEffect, useCallback, useMemo, useRef, useLayoutEffect } from 'react'
import { useSearchParams } from 'react-router-dom'
import { api } from '../lib/api'
import { fmtBytes } from '../lib/fmt'
import { Badge, Empty, Loading, Modal } from './ui'
import { useIsMobile } from '../lib/useIsMobile'
import { useToast } from './Layout'
import { LineGroupDrawer } from './LineGroupDrawer'
import SegTrendModal from './SegTrendModal'
import { ScoreChip, gradeMeta, fmtClock } from './lineGroupUi'
import { RuleFormModal, ruleToForm, ruleFormToPayload } from './RuleFormModal'

// Network topology page (design §8.1 + approved mockup v2). Three columns
// 入口 → 中转 → 出口; a chain's curve color identifies it across the graph,
// the chips and the list; line width encodes today's traffic; a down
// segment renders as a red dashed line. Grouped chains additionally carry
// their line-group state and open the management drawer. Candidate
// (non-active) chains are NOT drawn in the graph — they live in the group
// expansion rows, exactly as the mockup specifies.

const PALETTE = ['#d08a62', '#34d399', '#60a5fa', '#fbbf24', '#a78bfa', '#f472b6', '#2dd4bf', '#f97066', '#a3e635', '#facc15']

function fmtHM(unix) {
  if (!unix) return ''
  const d = new Date(unix * 1000)
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

function latDotColor(ms) {
  if (ms === null || ms === undefined) return '#8a7d70'
  if (ms < 80) return '#34d399'
  if (ms < 180) return '#fbbf24'
  return '#f97066'
}

const STATUS_META = {
  ok: { label: '正常', color: 'green' },
  degraded: { label: '拥挤', color: 'amber' },
  down: { label: '不通', color: 'red' },
  unknown: { label: '未知', color: 'gray' },
}

// Flag renders the small bundled flag image for an ISO country code.
// Bundled SVGs (not emoji: Windows cannot render emoji flags). A missing
// code or a failed load renders nothing — never a guessed flag.
function Flag({ cc }) {
  const [bad, setBad] = useState(false)
  if (!cc || bad) return null
  return (
    <img src={`/flags/${cc.toLowerCase()}.svg`} alt={cc} title={cc} onError={() => setBad(true)}
      className="inline-block w-[18px] h-[14px] rounded-[2px] object-cover flex-none"
      style={{ boxShadow: 'inset 0 0 0 1px rgba(0,0,0,.10)' }} />
  )
}

const SWITCH_REASON_LABEL = { hard_fail: '硬故障', quality: '质量优化', manual: '手动切换', rollback: '回滚' }

export default function TopologyView({ admin, lockedUserId }) {
  const isMobile = useIsMobile()
  const toast = useToast()
  const [params, setParams] = useSearchParams()
  const [data, setData] = useState(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(true)
  const [filterBad, setFilterBad] = useState(false)
  const [widthMode, setWidthMode] = useState('today') // line-width caliber: today | recent (5 min)
  // lockedUserId (user-detail 拓扑 tab): pin the server-side user filter
  // to that user and hide the filter select — same ?user_id= mechanism
  // as the admin page's own user filter, just not changeable.
  const [userFilter, setUserFilter] = useState(lockedUserId ? String(lockedUserId) : '')
  useEffect(() => { if (lockedUserId) setUserFilter(String(lockedUserId)) }, [lockedUserId])
  const [graphOpen, setGraphOpen] = useState(true)
  const [expanded, setExpanded] = useState(null) // rule_id
  const [hlNode, setHlNode] = useState(null) // highlighted node key
  const [drawerGroup, setDrawerGroup] = useState(null)
  const [trend, setTrend] = useState(null) // {segs, initial} for SegTrendModal

  const nodeNameOf = useCallback((id) => {
    const n = (data?.nodes || []).find(x => x.id === id)
    return n ? n.name : `#${id}`
  }, [data])
  const segDescriptor = useCallback((sg) => ({
    from: sg.from_node_id,
    to: sg.to_node_id,
    target: sg.target || '',
    label: sg.to_node_id === 0
      ? `${nodeNameOf(sg.from_node_id)} → 出口 ${sg.target}`
      : `${nodeNameOf(sg.from_node_id)} → ${nodeNameOf(sg.to_node_id)}`,
  }), [nodeNameOf])
  const openSegTrend = useCallback((c, segIdx) => {
    const segs = (c.segments || []).map(segDescriptor)
    if (!segs.length) return
    let initial = segIdx ?? 0
    if (segIdx === undefined) {
      let worst = -1
      ;(c.segments || []).forEach((sg, i) => {
        if (sg.measured && sg.ewma_ms > worst) { worst = sg.ewma_ms; initial = i }
      })
    }
    setTrend({ segs, initial })
  }, [segDescriptor])
  const [probe, setProbe] = useState({}) // rule_id -> payload | 'loading'
  const [extraNodes, setExtraNodes] = useState([])
  const [extraNodesError, setExtraNodesError] = useState('')
  // --- Topology drag interactions (admin only; design 拓扑交互设计稿 §3–§7).
  // User side never mounts any of this state into handlers: TopoGraph only
  // receives drag callbacks when `admin` is true.
  const [showCandidates, setShowCandidates] = useState(false)
  const [switchMarks, setSwitchMarks] = useState({}) // group_id -> latest applied switch-log entry
  const [confirmState, setConfirmState] = useState(null) // rewire | switch confirmation
  const [preview, setPreview] = useState(null)
  const [previewError, setPreviewError] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [flashRuleId, setFlashRuleId] = useState(null)
  const [focusChain, setFocusChain] = useState(null) // {rule_id, nonce}
  const [createOpen, setCreateOpen] = useState(false)
  const [createInitial, setCreateInitial] = useState(null)
  const [createData, setCreateData] = useState(null) // {nodes, bindings, users}
  const [tempLine, setTempLine] = useState(null) // {entryId, viaId?, exit?} while the create form is open

  const load = useCallback(() => {
    setLoading(true)
    const q = admin && userFilter ? `?user_id=${userFilter}` : ''
    api.get(`${admin ? '/topology' : '/my/topology'}${q}`)
      .then(d => { setData(d); setError('') })
      .catch(e => setError(e.message))
      .finally(() => setLoading(false))
  }, [admin, userFilter])

  useEffect(() => { load() }, [load])

  // Candidate display (§5.1/§5.3 layer 1): when the toggle opens, fetch each
  // group's latest applied switch so the former active candidate can carry
  // its 「原主链 · HH:MM 切走」 mark and the group chip its tooltip.
  useEffect(() => {
    if (!showCandidates || !data?.groups?.length) return
    const base = admin ? '/line-groups' : '/my/line-groups'
    let cancelled = false
    for (const g of data.groups) {
      api.get(`${base}/${g.id}/switch-log?limit=1`)
        .then(d => {
          const e = (d.entries || []).find(x => x.result === 'applied' || x.result === 'degraded') || (d.entries || [])[0]
          if (!cancelled && e) setSwitchMarks(m => ({ ...m, [g.id]: e }))
        })
        .catch(() => {})
    }
    return () => { cancelled = true }
  }, [showCandidates, data, admin])

  const flashChain = useCallback((ruleId) => {
    setFlashRuleId(ruleId)
    setTimeout(() => setFlashRuleId(cur => (cur === ruleId ? null : cur)), 1300)
  }, [])

  // A legal segment drop landed (TopoGraph already did the front-end
  // pre-judgement): open the confirmation modal. Rewires run the server
  // preview (§4.3); group drops reuse the switch confirmation caliber (§4.4).
  const handleRewireDrop = useCallback((info) => {
    if (!admin) return
    setPreview(null)
    setPreviewError('')
    setConfirmState(info)
    if (info.kind === 'rewire') {
      api.post(`/rules/${info.chain.rule_id}/rewire/preview`, { via_node_ids: info.newVias, exit: info.newExit })
        .then(d => setPreview(d))
        .catch(e => setPreviewError(e.message || '预检失败'))
    }
  }, [admin])

  const submitConfirm = async () => {
    const cs = confirmState
    if (!cs || submitting) return
    setSubmitting(true)
    try {
      if (cs.kind === 'switch') {
        await api.post(`/line-groups/${cs.group.id}/switch`, { chain_id: cs.candidate.id, via: 'topology-drag' })
        toast(`已切换：${cs.chain.rule_name} → 候选 ${cs.candidateIndex + 1}`)
        setConfirmState(null)
        flashChain(cs.chain.rule_id)
        load()
      } else {
        // Rebuild the full edit payload from the live rule (Detail.jsx edit
        // flow), then override only the path and stamp the drag source.
        const d = await api.get(`/rules/${cs.chain.rule_id}`)
        const rule = d.rule || d
        const form = { ...ruleToForm(rule), via_node_ids: cs.newVias, exit: cs.newExit }
        const payload = { ...ruleFormToPayload(form), via: 'topology-drag' }
        await api.put(`/rules/${cs.chain.rule_id}`, payload)
        toast(`已改链：${cs.chain.rule_name} → ${cs.targetName}`)
        setConfirmState(null)
        flashChain(cs.chain.rule_id)
        load()
      }
    } catch (e) {
      // Local topology data was never mutated, so the old graph is already
      // back on screen; surface the server's own words.
      toast(e.message || '操作失败', 'error')
      setConfirmState(null)
    } finally {
      setSubmitting(false)
    }
  }

  // ＋ handle drop (§6): load the create form's data exactly like the rules
  // list page does, then open RuleFormModal with only the dragged path set.
  const handleCreateDrop = useCallback(async (info) => {
    if (!admin) return
    try {
      const [rulesRes, bindRes] = await Promise.all([
        createData ? Promise.resolve(null) : api.get('/rules'),
        createData ? Promise.resolve(null) : api.get('/node-bindings'),
      ])
      let cd = createData
      if (!cd) {
        cd = {
          nodes: (rulesRes?.nodes || []).filter(n => n.node_type !== 'self'),
          users: (rulesRes?.users || []).filter(u => u.username !== 'admin'),
          bindings: bindRes?.bindings || [],
        }
        setCreateData(cd)
      }
      setCreateInitial(info.viaId
        ? { node_id: info.entryId, via_node_ids: [info.viaId] }
        : { node_id: info.entryId, exit: info.exit })
      setTempLine(info)
      setCreateOpen(true)
    } catch (e) {
      toast(e.message || '加载建规则数据失败', 'error')
    }
  }, [admin, createData, toast])

  const submitCreate = async (form) => {
    const res = await api.post('/rules', ruleFormToPayload(form))
    toast('规则已创建')
    setCreateOpen(false)
    setTempLine(null)
    if (res?.rule?.id) flashChain(res.rule.id)
    load()
  }

  const toggleExpand = useCallback((ruleId) => {
    setExpanded(cur => {
      const next = cur === ruleId ? null : ruleId
      if (next) setFocusChain({ rule_id: ruleId, nonce: Date.now() })
      return next
    })
  }, [])

  // Deep link from rule list badges: /topology?group=<id> opens the drawer.
  useEffect(() => {
    const gid = params.get('group')
    if (gid && data) {
      setDrawerGroup(parseInt(gid, 10))
      params.delete('group')
      setParams(params, { replace: true })
    }
  }, [data, params, setParams])

  // User side: granted nodes feed the candidate picker (referenced-only
  // nodes from the topology payload are not enough to build new chains).
  useEffect(() => {
    if (admin) return
    api.get('/my/rules').then(d => { setExtraNodes(d.nodes || []); setExtraNodesError('') }).catch(e => setExtraNodesError(e.message || '加载失败'))
  }, [admin])

  const pickerNodes = useMemo(() => {
    const byId = new Map()
    for (const n of [...(data?.nodes || []), ...extraNodes]) {
      if (n && n.id) byId.set(n.id, n)
    }
    return [...byId.values()]
  }, [data, extraNodes])

  const chains = useMemo(() => {
    const all = data?.chains || []
    return all.map((c, i) => ({ ...c, color: PALETTE[i % PALETTE.length] }))
  }, [data])

  const visibleChains = useMemo(() => {
    let out = chains
    if (filterBad) out = out.filter(c => c.status === 'down' || c.status === 'degraded')
    if (hlNode) {
      out = out.filter(c => chainMatchesKey(c, hlNode))
    }
    return out
  }, [chains, filterBad, hlNode])

  const groupById = useMemo(() => {
    const m = new Map()
    for (const g of data?.groups || []) m.set(g.id, g)
    return m
  }, [data])

  const owners = useMemo(() => {
    const m = new Map()
    for (const c of data?.chains || []) {
      if (c.owner_id) m.set(c.owner_id, c.owner_name || `#${c.owner_id}`)
    }
    return [...m.entries()]
  }, [data])

  const runProbe = async (ruleId) => {
    setProbe(p => ({ ...p, [ruleId]: 'loading' }))
    try {
      const res = await fetch(`/api/probe-chain?rule_id=${ruleId}`, { credentials: 'same-origin' })
      const d = await res.json()
      setProbe(p => ({ ...p, [ruleId]: d }))
    } catch {
      setProbe(p => ({ ...p, [ruleId]: { ok: false, error: '探测请求失败' } }))
    }
  }

  if (loading && !data) return <Loading />
  if (error && !data) {
    return <Empty title="加载失败" desc={error}><button onClick={load} className="btn-secondary text-xs mt-3">重试</button></Empty>
  }
  if (!data) return null

  const summary = data.summary || {}

  return (
    <div>
      {extraNodesError && (
        <div className="border-[1.5px] border-rose-500/50 rounded-xl px-4 py-2.5 mb-4 text-[13px] text-rose-600 dark:text-rose-400">
          候选节点列表加载失败（{extraNodesError}），节点池可能不完整，新建线路组时请先刷新页面确认节点齐全。
        </div>
      )}
      {!data.autoswitch_enabled && (
        <div className="border-[1.5px] border-amber-500/60 rounded-xl px-4 py-2.5 mb-4 text-[13px] text-ink-soft">
          全局自动切换未开启：系统持续采样观察，拓扑延迟与段分数照常更新，但不会自动切链；线路组仍可手动切换。在「系统设置 · 线路切换」里开启总开关后，自动切换生效。
        </div>
      )}

      <section className="card mb-[18px]">
        <div className="flex items-center gap-3 flex-wrap px-[22px] pt-4 pb-3">
          <div className="text-[17px] font-bold text-ink">网络拓扑</div>
          <div className="text-[13px] text-ink-mut">线色 = 链 · 线宽 = {widthMode === 'today' ? '今日流量' : '近 5 分钟速率'} · 红虚线 = 不通 · 线上数字 = 段延迟（采样趋势，非整链实测） · 直连链走中转列下方通道 · 点服务器或链看详情{admin ? ' · 拖段旁手柄可改链 · 拖入口 ＋ 可建规则' : ''}</div>
          <span className="flex-1" />
          {admin && !lockedUserId && owners.length > 0 && (
            <select className="input-field !w-auto text-[13px]" value={userFilter} onChange={e => setUserFilter(e.target.value)}>
              <option value="">全部用户</option>
              {owners.map(([id, name]) => <option key={id} value={id}>{name}</option>)}
            </select>
          )}
          <div className="inline-flex rounded-full border-[1.5px] border-line p-0.5">
            <button className={`px-3 py-1 rounded-full text-[12.5px] font-semibold border ${!filterBad ? 'text-[color:var(--brand-from)] border-[color:var(--brand-from)]' : 'text-ink-mut border-transparent'}`}
              style={!filterBad ? { background: 'rgba(208,138,98,.12)' } : undefined}
              onClick={() => setFilterBad(false)}>全部链</button>
            <button className={`px-3 py-1 rounded-full text-[12.5px] font-semibold border ${filterBad ? 'text-[color:var(--brand-from)] border-[color:var(--brand-from)]' : 'text-ink-mut border-transparent'}`}
              style={filterBad ? { background: 'rgba(208,138,98,.12)' } : undefined}
              onClick={() => setFilterBad(true)}>只看有问题的</button>
          </div>
          <div className="inline-flex rounded-full border-[1.5px] border-line p-0.5" title="线宽口径">
            <button className={`px-3 py-1 rounded-full text-[12.5px] font-semibold border ${widthMode === 'today' ? 'text-[color:var(--brand-from)] border-[color:var(--brand-from)]' : 'text-ink-mut border-transparent'}`}
              style={widthMode === 'today' ? { background: 'rgba(208,138,98,.12)' } : undefined}
              onClick={() => setWidthMode('today')}>今日流量</button>
            <button className={`px-3 py-1 rounded-full text-[12.5px] font-semibold border ${widthMode === 'recent' ? 'text-[color:var(--brand-from)] border-[color:var(--brand-from)]' : 'text-ink-mut border-transparent'}`}
              style={widthMode === 'recent' ? { background: 'rgba(208,138,98,.12)' } : undefined}
              onClick={() => setWidthMode('recent')}>近5分钟速率</button>
          </div>
          <button type="button" role="switch" aria-checked={showCandidates}
            className={`px-3 py-1 rounded-full text-[12.5px] font-semibold border-[1.5px] ${showCandidates ? 'text-[color:var(--brand-from)] border-[color:var(--brand-from)]' : 'text-ink-mut border-line'}`}
            style={showCandidates ? { background: 'rgba(208,138,98,.12)' } : undefined}
            onClick={() => setShowCandidates(v => !v)}>显示候选链</button>
          {!isMobile && (
            <button className="btn-secondary text-xs" onClick={() => setGraphOpen(!graphOpen)}>{graphOpen ? '收起' : '展开'}</button>
          )}
          <button className="btn-secondary text-xs" onClick={load}>刷新</button>
        </div>

        {(data.groups || []).length > 0 && (
          <div className="flex gap-2 flex-wrap px-[22px] pb-3">
            {(data.groups || []).map(g => {
              const chain = chains.find(c => c.group_id === g.id)
              const mark = switchMarks[g.id]
              const fromIdx = mark ? (g.chains || []).findIndex(x => x.id === mark.from_chain) : -1
              const chipTitle = mark && fromIdx >= 0
                ? `由候选${fromIdx + 1}切来 · ${SWITCH_REASON_LABEL[mark.reason] || mark.reason || ''}`
                : undefined
              return (
                <button key={g.id} onClick={() => setDrawerGroup(g.id)} title={chipTitle}
                  className="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-full border-[1.5px] border-line-soft text-[12.5px] font-semibold text-ink-soft hover:border-[color:var(--brand-from)]">
                  <span className="w-[9px] h-[9px] rounded-full flex-none" style={{ background: chain?.color || '#8a7d70' }} />
                  {g.name || g.rule_name}
                  <span className="text-ink-mut font-semibold">{g.mode === 'auto' ? '自动' : '锁定'}</span>
                  {g.last_switch_at > 0 && <span className="text-ink-mut font-semibold">已切换 {fmtHM(g.last_switch_at)}</span>}
                </button>
              )
            })}
          </div>
        )}

        {!isMobile && graphOpen && (
          <TopoGraph chains={visibleChains} nodes={data.nodes || []} hlNode={hlNode} setHlNode={setHlNode}
            widthMode={widthMode}
            onSelectChain={toggleExpand}
            onSegTrend={openSegTrend}
            admin={admin}
            bindings={admin ? (data.bindings || []) : []}
            groups={data.groups || []}
            showCandidates={showCandidates}
            switchMarks={switchMarks}
            flashRuleId={flashRuleId}
            focusChain={focusChain}
            tempLine={createOpen ? tempLine : null}
            onRewireDrop={admin ? handleRewireDrop : undefined}
            onCreateDrop={admin ? handleCreateDrop : undefined} />
        )}
        {isMobile && (
          <div className="px-[22px] pb-3 text-xs text-ink-mut">手机版不绘制拓扑图，请在下方链路一览里查看与管理线路组。</div>
        )}
      </section>

      <section className="card">
        <div className="flex items-center gap-3 px-[22px] pt-4 pb-2 flex-wrap">
          <div className="text-[16px] font-bold text-ink">链路一览</div>
          <div className="text-[13px] text-ink-mut">
            共 {summary.rules ?? chains.length} 条链 · 今日总流量 {fmtBytes(summary.today_bytes || 0)}
            {summary.down > 0 && <span className="text-rose-500 font-semibold"> · 不通 {summary.down}</span>}
            {summary.degraded > 0 && <span className="text-amber-500 font-semibold"> · 拥挤 {summary.degraded}</span>}
          </div>
        </div>
        <div className="px-[22px] pb-4">
          {visibleChains.length === 0 && <div className="text-[13.5px] text-ink-mut py-4">没有符合条件的链。</div>}
          {visibleChains.map(c => {
            const group = c.group_id ? groupById.get(c.group_id) : null
            const activeChain = group?.chains.find(x => x.is_active)
            const st = STATUS_META[c.status] || STATUS_META.unknown
            const isOpen = expanded === c.rule_id
            return (
              <div key={c.rule_id} className={`border-b-[1.5px] border-line-soft last:border-0 ${filterBad || hlNode ? '' : ''} ${c.status === 'ok' && (filterBad) ? 'opacity-40' : ''}`}>
                <div className="flex items-center gap-2.5 py-3 cursor-pointer flex-wrap" onClick={() => toggleExpand(c.rule_id)}>
                  <span className="w-[10px] h-[10px] rounded-full flex-none" style={{ background: c.color }} />
                  <span className="text-[15px] font-semibold text-ink">{c.rule_name}</span>
                  {c.disabled && <Badge color="amber">停用</Badge>}
                  {admin && c.owner_name && <span className="text-xs text-ink-mut">{c.owner_name}</span>}
                  {group && (
                    <>
                      <Badge color={group.mode === 'auto' ? 'blue' : 'gray'}>{group.mode === 'auto' ? '自动' : '锁定'}</Badge>
                      {activeChain && <ScoreChip score={activeChain.score} grade={activeChain.grade} coarse={activeChain.coarse} />}
                      {group.drift && <Badge color="amber">已暂停（手动改链）</Badge>}
                      {group.last_switch_at > 0 && <span className="text-xs text-ink-mut">已切换 {fmtClock(group.last_switch_at)}</span>}
                    </>
                  )}
                  {!group && <Badge color={st.color}>{st.label}</Badge>}
                  <span className="flex-1" />
                  <span className="w-2 h-2 rounded-full flex-none" style={{ background: latDotColor(c.latency_ms) }} />
                  <span className="text-[13px] text-ink-soft font-mono">{c.latency_ms !== null && c.latency_ms !== undefined ? `${Math.round(c.latency_ms)} ms` : '—'}</span>
                  <span className="text-[13px] text-ink-soft font-mono">{fmtBytes(c.today_bytes)}</span>
                  {group && (
                    <button className="btn-secondary text-xs" onClick={(e) => { e.stopPropagation(); setDrawerGroup(group.id) }}>管理</button>
                  )}
                  <span className="text-ink-mut text-xs">{isOpen ? '▴' : '▾'}</span>
                </div>

                {isOpen && (
                  <div className="pb-4 pl-[22px]">
                    <div className="text-[13px] text-ink-soft mb-2">
                      路径：{c.hops.map(h => h.name).join(' → ') || '—'} → 出口 {c.exit}
                      {c.segments && c.segments.length > 0 && (
                        <span className="text-ink-mut">
                          {' · '}段质量：{c.segments.map((sg, i) => (
                            <button key={i} type="button" title="看这一段的延迟趋势"
                              onClick={(e) => { e.stopPropagation(); openSegTrend(c, i) }}
                              className="mr-2 underline decoration-dotted underline-offset-2 hover:text-[color:var(--brand-from)]">
                              {sg.measured ? `${gradeMeta(sg.grade).label} ${Math.round(sg.ewma_ms)}ms` : sg.known ? gradeMeta(sg.grade).label : '未测'}
                            </button>
                          ))}
                        </span>
                      )}
                    </div>
                    {group && (
                      <div className="mb-3">
                        <div className="text-xs font-bold text-ink-mut mb-1.5">线路组候选（{group.chains.length}）</div>
                        {group.chains.map((cc, i) => (
                          <div key={cc.id} className="flex items-center gap-2 py-1.5 text-[13px] flex-wrap">
                            <span className="text-ink-soft">候选 {i + 1} · {cc.label}</span>
                            <ScoreChip score={cc.score} grade={cc.grade} coarse={cc.coarse} />
                            {cc.is_active && <Badge color="blue">生效中</Badge>}
                            {!cc.feasible && <Badge color="red">不可行</Badge>}
                          </div>
                        ))}
                        <button className="btn-secondary text-xs mt-1.5" onClick={() => setDrawerGroup(group.id)}>打开线路组管理</button>
                      </div>
                    )}
                    <div>
                      <button className="btn-secondary text-xs" disabled={probe[c.rule_id] === 'loading'}
                        onClick={() => runProbe(c.rule_id)}>
                        {probe[c.rule_id] === 'loading' ? '实测中…' : '逐跳即时实测'}
                      </button>
                      {c.segments && c.segments.length > 0 && (
                        <button className="btn-secondary text-xs ml-2" onClick={() => openSegTrend(c)}>
                          段延迟趋势
                        </button>
                      )}
                      {probe[c.rule_id] && probe[c.rule_id] !== 'loading' && (
                        <div className="text-[13px] text-ink-soft mt-2">
                          {probe[c.rule_id].hops?.length > 0 ? (
                            <>
                              {probe[c.rule_id].hops.map((h, i) => (
                                <span key={i} className="mr-3">
                                  {h.node}：{h.error ? <span className="text-rose-500">{h.error}</span> : `${h.latency_ms}ms`}
                                  {i < probe[c.rule_id].hops.length - 1 ? ' →' : ''}
                                </span>
                              ))}
                              <span className="font-semibold">合计 {probe[c.rule_id].ok ? `${probe[c.rule_id].latency_ms}ms` : '不通'}</span>
                            </>
                          ) : (
                            <span>{probe[c.rule_id].ok ? `可达 · ${probe[c.rule_id].latency_ms}ms` : (probe[c.rule_id].error || '不通')}</span>
                          )}
                          <span className="text-ink-mut ml-2">（即时实测口径，与候选分数的趋势口径不同）</span>
                        </div>
                      )}
                    </div>
                  </div>
                )}
              </div>
            )
          })}
          <div className="text-xs text-ink-mut leading-relaxed pt-3">
            点链看逐跳（即时实测）；点线上的延迟数字或「段延迟趋势」看该段近 48 小时的采样趋势。候选链分数为段分趋势口径，与逐跳实测不是同一口径，不混排。
          </div>
        </div>
      </section>

      {drawerGroup && (
        <LineGroupDrawer groupId={drawerGroup} admin={admin} nodes={pickerNodes}
          onClose={() => setDrawerGroup(null)} onChanged={load} />
      )}
      {trend && (
        <SegTrendModal admin={admin} segs={trend.segs} initial={trend.initial}
          onClose={() => setTrend(null)} />
      )}
      {confirmState && (
        <TopoConfirmModal
          cs={confirmState}
          nodeNameOf={nodeNameOf}
          allChains={chains}
          preview={preview}
          previewError={previewError}
          submitting={submitting}
          onClose={() => { if (!submitting) setConfirmState(null) }}
          onSubmit={submitConfirm} />
      )}
      {admin && createOpen && createData && (
        <RuleFormModal
          open={createOpen}
          onClose={() => { setCreateOpen(false); setTempLine(null) }}
          title="创建规则" submitLabel="创建规则"
          nodes={createData.nodes} bindings={createData.bindings} users={createData.users}
          initial={createInitial} pathPrefill
          onSubmit={submitCreate} />
      )}
    </div>
  )
}

// Confirmation for a topology drag (§4.3 / §4.4). Rewires show the old → new
// path pills plus the server preview's checks verbatim; a single failed
// check disables the confirm button. Group drops show the switch caliber
// instead (candidate score, rate-limit state, mode / dwell info).
function TopoConfirmModal({ cs, nodeNameOf, allChains, preview, previewError, submitting, onClose, onSubmit }) {
  const isSwitch = cs.kind === 'switch'
  const chain = cs.chain
  const checks = preview?.checks || []
  const anyFail = checks.some(x => x.ok === false)
  const confirmDisabled = submitting || (!isSwitch && (!preview || !!previewError || anyFail))
  const pill = (label, tone) => (
    <span key={label} className={`px-2 py-1 rounded-md border-[1.5px] text-[12.5px] font-semibold ${tone === 'del' ? 'border-rose-400 text-rose-500 line-through' : tone === 'add' ? 'border-emerald-400 text-emerald-600' : 'border-line-soft text-ink-soft bg-raised'}`}>{label}</span>
  )
  const pathRow = (vias, exit, otherVias, otherExit) => (
    <div className="flex items-center gap-1.5 flex-wrap">
      {pill(nodeNameOf(chain.entry_node_id))}
      {(vias || []).map((id, i) => (
        <span key={`v${i}`} className="inline-flex items-center gap-1.5">
          <span className="text-ink-mut">→</span>
          {pill(nodeNameOf(id), !(otherVias || []).includes(id) ? (isSwitch ? undefined : (vias === cs.newVias ? 'add' : 'del')) : undefined)}
        </span>
      ))}
      <span className="text-ink-mut">→</span>
      {pill(`出口 ${exit}`, exit !== otherExit ? (vias === cs.newVias ? 'add' : 'del') : undefined)}
    </div>
  )
  const sameNodeOthers = (allChains || []).filter(x => x.rule_id !== chain.rule_id && x.entry_node_id === chain.entry_node_id).length
  return (
    <Modal open onClose={onClose} title={isSwitch ? '切换候选确认' : '改链确认'} wide>
      <div className="space-y-4 text-[13.5px] text-ink-soft">
        <div className="flex items-center gap-2 flex-wrap">
          <span className="w-[10px] h-[10px] rounded-full flex-none" style={{ background: chain.color }} />
          <span className="font-bold text-ink text-[15px]">{chain.rule_name}</span>
          {chain.owner_name && <span className="text-ink-mut">{chain.owner_name}</span>}
          <span className="text-ink-mut">· 拖拽来源：拓扑图</span>
        </div>

        {isSwitch ? (
          <>
            <div>
              <div className="text-xs font-bold text-ink-mut mb-1.5">当前生效</div>
              {pathRow(cs.oldVias, chain.exit, cs.oldVias, chain.exit)}
            </div>
            <div>
              <div className="text-xs font-bold text-ink-mut mb-1.5">切换到候选 {cs.candidateIndex + 1}</div>
              {pathRow(cs.candidate.via_node_ids || [], chain.exit, cs.oldVias, chain.exit)}
            </div>
            <div className="flex items-center gap-2 flex-wrap">
              <span>候选质量：</span>
              <ScoreChip score={cs.candidate.score} grade={cs.candidate.grade} coarse={cs.candidate.coarse} />
              {!cs.candidate.feasible && <Badge color="red">不可行{cs.candidate.block_reason ? `：${cs.candidate.block_reason}` : ''}</Badge>}
            </div>
            <div className="leading-relaxed">
              线路组模式：{cs.group.mode === 'auto' ? '自动' : '锁定当前'}
              {cs.group.last_switch_at > 0 && <> · 最近切换 {fmtClock(cs.group.last_switch_at)}</>}
              {cs.group.suppress_reason && <div className="text-amber-500">{cs.group.suppress_reason}</div>}
              {cs.group.rate_full && <div className="text-amber-500 font-semibold">当前可能已跑满限速，手动切换计入全局切换限速池，可能被限速拒绝。</div>}
            </div>
          </>
        ) : (
          <>
            <div>
              <div className="text-xs font-bold text-ink-mut mb-1.5">旧路径</div>
              {pathRow(cs.oldVias, chain.exit, cs.newVias, cs.newExit)}
            </div>
            <div>
              <div className="text-xs font-bold text-ink-mut mb-1.5">新路径</div>
              {pathRow(cs.newVias, cs.newExit, cs.oldVias, chain.exit)}
            </div>
            {preview?.resolved_path?.length > 0 && (
              <div className="text-ink-mut">服务端解析路径：{preview.resolved_path.map(p => p.name).join(' → ')}{preview.exit ? ` → 出口 ${preview.exit}` : ''}</div>
            )}
            <div>
              <div className="text-xs font-bold text-ink-mut mb-1.5">复查（服务端预检）</div>
              {previewError && <div className="text-rose-500">预检失败：{previewError}</div>}
              {!preview && !previewError && <div className="text-ink-mut">预检中…</div>}
              {checks.map((x, i) => (
                <div key={x.key || i} className="flex items-start gap-2 py-0.5">
                  <span className={x.ok ? 'text-emerald-500 font-bold' : 'text-rose-500 font-bold'}>{x.ok ? '✓' : '✗'}</span>
                  <span className="font-semibold text-ink">{x.label}</span>
                  {x.message && <span className="text-ink-mut">{x.message}</span>}
                </div>
              ))}
              {preview?.entry_endpoint && <div className="text-ink-mut mt-1">入口保持不变：{preview.entry_endpoint}（客户端地址不用改）</div>}
            </div>
          </>
        )}

        <div className="border-t border-line-soft pt-3 leading-relaxed">
          受影响规则 1 条（{chain.rule_name}）；同入口节点其它 {sameNodeOthers} 条链不受影响。
          {isSwitch
            ? '切换会立即重新下发该规则，存量连接可能短暂中断。'
            : '改链瞬间存量连接可能短暂中断；计费仍按末跳计一次，跳数变化不改计费口径。'}
        </div>

        <div className="flex items-center justify-end gap-3 pt-1">
          <button type="button" className="btn-secondary" onClick={onClose} disabled={submitting}>取消</button>
          <button type="button" className="btn-primary" onClick={onSubmit} disabled={confirmDisabled}>
            {submitting ? '提交中…' : isSwitch ? '确认切换' : '确认改链'}
          </button>
        </div>
      </div>
    </Modal>
  )
}

function chainKeys(c) {
  const keys = (c.hops || []).map(h => `n:${h.node_id}`)
  keys.push(`x:${c.exit}`)
  return keys
}

// A chain matches a highlight key when the key is one of its hop/exit
// anchors, or the merged exit-host card it terminates at.
function chainMatchesKey(c, key) {
  if (!key) return true
  if (chainKeys(c).includes(key)) return true
  return key === `xh:${c.exit_host || c.exit}`
}

// Logical via list of a chain: the backend contract field when present,
// hops-derived otherwise (physical hops coincide with logical legs exactly
// when `draggable` holds).
function logicalVias(c) {
  if (Array.isArray(c.via_node_ids)) return c.via_node_ids.map(Number)
  return (c.hops || []).slice(1).map(h => h.node_id)
}

function chainDraggable(c) {
  if (typeof c.draggable === 'boolean') return c.draggable
  return (c.segments || []).length === logicalVias(c).length + 1
}

function editDistance(a, b) {
  const dp = Array.from({ length: a.length + 1 }, (_, i) => [i, ...Array(b.length).fill(0)])
  for (let j = 0; j <= b.length; j++) dp[0][j] = j
  for (let i = 1; i <= a.length; i++) {
    for (let j = 1; j <= b.length; j++) {
      dp[i][j] = Math.min(dp[i - 1][j] + 1, dp[i][j - 1] + 1, dp[i - 1][j - 1] + (a[i - 1] === b[j - 1] ? 0 : 1))
    }
  }
  return dp[a.length][b.length]
}

// TopoGraph renders the three-column SVG curve graph. Node boxes are real
// DOM elements (measured after layout); curves are drawn between measured
// anchor points so the graph stays correct at any width.
//
// Phase-1 drag interactions (admin only — for admin=false no drag handlers
// or handles are rendered at all): segment handles rewire a chain or switch
// a line-group candidate, the entry ＋ handle opens the create form, and
// the canvas supports pan / Ctrl-wheel zoom / reset via a CSS transform on
// the stage. Drop hit-testing always uses screen coordinates
// (elementFromPoint + getBoundingClientRect), never internal coordinates.
function TopoGraph({ chains, nodes, hlNode, setHlNode, onSelectChain, onSegTrend, widthMode,
  admin = false, bindings = [], groups = [], showCandidates = false, switchMarks = {},
  flashRuleId = null, focusChain = null, tempLine = null, onRewireDrop, onCreateDrop }) {
  const viewportRef = useRef(null)
  const stageRef = useRef(null)
  const boxRefs = useRef(new Map())
  const [geom, setGeom] = useState({ w: 0, h: 0, pts: {} })
  const [view, setView] = useState({ x: 0, y: 0, k: 1 })
  const viewRef = useRef(view)
  viewRef.current = view
  const geomRef = useRef(geom)
  geomRef.current = geom
  const [drag, setDrag] = useState(null)
  const dragRef = useRef(null)
  const panRef = useRef(null)
  const [panning, setPanning] = useState(false)

  const nodeById = useMemo(() => new Map((nodes || []).map(n => [n.id, n])), [nodes])
  const groupByIdLocal = useMemo(() => new Map((groups || []).map(g => [g.id, g])), [groups])

  // Candidate (non-active) chains of every group, drawn only when the
  // 显示候选链 toggle is on (§5.1).
  const candidateChains = useMemo(() => {
    if (!showCandidates) return []
    const out = []
    for (const g of groups || []) {
      const active = (chains || []).find(c => c.group_id === g.id)
      for (const cand of (g.chains || []).filter(x => !x.is_active)) {
        out.push({ group: g, cand, color: active?.color || '#8a7d70' })
      }
    }
    return out
  }, [showCandidates, groups, chains])

  const { entries, transits, exits } = useMemo(() => {
    const e = new Map(), t = new Map(), x = new Map()
    for (const c of chains) {
      const hops = c.hops || []
      hops.forEach((h, i) => {
        const item = { key: `n:${h.node_id}`, id: h.node_id, name: h.name, online: h.online, country: h.country || '', sub: h.online === false ? '离线' : '在线' }
        if (i === 0) e.set(item.key, item)
        else t.set(item.key, item)
      })
      // Exits merge by host: one card per host, its ports spread along the
      // card's left edge as separate curve anchors, so chains stay distinct
      // while the column stops fanning out one card per port.
      const host = c.exit_host || c.exit
      let xg = x.get(host)
      if (!xg) {
        xg = { key: `xh:${host}`, host, name: host, online: true, sub: '落地出口', country: '', ports: [] }
        x.set(host, xg)
      }
      if (!xg.country && c.exit_country) xg.country = c.exit_country
      let p = xg.ports.find(pp => pp.exit === c.exit)
      if (!p) {
        p = { exit: c.exit, port: c.exit_port, chains: 0 }
        xg.ports.push(p)
      }
      p.chains++
    }
    // Candidate-only transit nodes join the transit column (marked as
    // candidate waypoints) so candidate paths have cards to anchor to.
    if (showCandidates) {
      for (const { cand } of candidateChains) {
        ;(cand.via_node_ids || []).forEach((id, i) => {
          const key = `n:${id}`
          if (e.has(key) || t.has(key)) return
          const n = nodeById.get(id)
          t.set(key, {
            key, id, name: n?.name || cand.via_names?.[i] || `#${id}`,
            online: n ? n.online !== false : true, country: n?.country || '',
            sub: '候选经由', candidateOnly: true,
          })
        })
      }
    }
    for (const xg of x.values()) {
      xg.ports.sort((a, b) => (a.port || 0) - (b.port || 0))
    }
    return { entries: [...e.values()], transits: [...t.values()], exits: [...x.values()] }
  }, [chains, showCandidates, candidateChains, nodeById])

  const measure = useCallback(() => {
    const vp = viewportRef.current
    const stage = stageRef.current
    if (!vp || !stage) return
    const vr = vp.getBoundingClientRect()
    const v = viewRef.current
    const pts = {}
    boxRefs.current.forEach((el, key) => {
      if (!el) return
      const r = el.getBoundingClientRect()
      // Undo the stage transform so stored points stay in stage-local
      // coordinates (the SVG's coordinate system).
      pts[key] = {
        x: (r.left - vr.left - v.x) / v.k, y: (r.top - vr.top - v.y) / v.k,
        w: r.width / v.k, h: r.height / v.k,
        cx: (r.left - vr.left - v.x) / v.k + r.width / v.k / 2,
        cy: (r.top - vr.top - v.y) / v.k + r.height / v.k / 2,
      }
    })
    // Synthesize one anchor per exit (host:port) along its merged host
    // card's left edge; segment paths target these, not the card center.
    for (const xg of exits) {
      const r = pts[xg.key]
      if (!r) continue
      xg.ports.forEach((p, i) => {
        const h = r.h / xg.ports.length
        pts[`x:${p.exit}`] = { x: r.x, y: r.y + h * i, w: 0, h, cx: r.x, cy: r.y + h * (i + 0.5) }
      })
    }
    setGeom({ w: stage.offsetWidth, h: stage.offsetHeight, pts })
  }, [exits])

  useLayoutEffect(() => { measure() }, [measure, chains, entries, transits, exits, hlNode, view, showCandidates])
  useEffect(() => {
    const onResize = () => measure()
    window.addEventListener('resize', onResize)
    const ro = typeof ResizeObserver !== 'undefined' && viewportRef.current ? new ResizeObserver(measure) : null
    if (ro && viewportRef.current) ro.observe(viewportRef.current)
    return () => { window.removeEventListener('resize', onResize); if (ro) ro.disconnect() }
  }, [measure])

  // Best-effort: when a chain is expanded in the list below, pan its entry
  // card towards the centre of the viewport (§7.3 alternative to a minimap).
  useEffect(() => {
    if (!focusChain) return
    try {
      const c = (chains || []).find(x => x.rule_id === focusChain.rule_id)
      const vp = viewportRef.current
      const pt = c && geomRef.current.pts[`n:${c.entry_node_id}`]
      if (!c || !vp || !pt) return
      setView(v => ({ ...v, x: Math.round(vp.clientWidth / 2 - v.k * pt.cx), y: Math.round(90 - v.k * pt.cy) }))
    } catch { /* best effort only */ }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [focusChain])

  const widthVal = (c) => widthMode === 'recent' ? (c.recent_bytes || 0) : (c.today_bytes || 0)
  const maxBytes = Math.max(1, ...chains.map(widthVal))
  const widthFor = (c) => 1.5 + 5.5 * Math.sqrt(widthVal(c) / maxBytes)

  const segPath = (a, b) => {
    if (!a || !b) return null
    const x1 = a.x + a.w, y1 = a.cy, x2 = b.x, y2 = b.cy
    const dx = Math.max(40, (x2 - x1) / 2)
    return { d: `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`, mx: (x1 + x2) / 2, my: (y1 + y2) / 2 }
  }

  // Direct chains (entry → exit with no transit hop) drawn straight would
  // run underneath the transit column's cards and get visually cut. They
  // instead dive into a bypass channel below the transit stack: one lane
  // per chain (ordered by entry height, so lanes nest instead of crossing),
  // horizontal run in the card-free band under the transit cards, chip on
  // the run. When the band would fall outside the canvas, the wrap grows
  // extra bottom padding to fit it (see padExtra below).
  const transitExtent = useMemo(() => {
    let top = Infinity, bottom = 0, left = Infinity, right = 0, any = false
    for (const it of transits) {
      const p = geom.pts[it.key]
      if (!p) continue
      any = true
      top = Math.min(top, p.y); bottom = Math.max(bottom, p.y + p.h)
      left = Math.min(left, p.x); right = Math.max(right, p.x + p.w)
    }
    return any ? { top, bottom, left, right } : null
  }, [geom, transits])

  const directLanes = useMemo(() => {
    const m = new Map()
    if (!transitExtent) return m
    const directs = chains.filter(c => chainKeys(c).length === 2)
    const sorted = [...directs].sort((c1, c2) => {
      const p1 = geom.pts[chainKeys(c1)[0]], p2 = geom.pts[chainKeys(c2)[0]]
      return (p1?.cy ?? 0) - (p2?.cy ?? 0)
    })
    sorted.forEach((c, i) => m.set(c.rule_id, transitExtent.bottom + 18 + i * 16))
    return m
  }, [geom, transitExtent, chains])

  const directPath = (a, b, laneY, ext) => {
    if (!a || !b || !ext || laneY === undefined) return null
    const x1 = a.x + a.w, y1 = a.cy, x2 = b.x, y2 = b.cy
    const gx1 = ext.left - 12, gx2 = ext.right + 12
    const d1 = Math.max(24, (gx1 - x1) / 2)
    const d2 = Math.max(24, (x2 - gx2) / 2)
    // Lanes are 16px apart but chips are ~22px tall: stagger alternate
    // lanes' chips horizontally so neighbours don't stack on each other.
    const laneIdx = Math.max(0, Math.round((laneY - ext.bottom - 18) / 16))
    const stagger = (laneIdx % 2 === 0 ? -1 : 1) * Math.min(64, (gx2 - gx1) / 4)
    return {
      d: `M ${x1} ${y1} C ${x1 + d1} ${y1}, ${gx1 - d1} ${laneY}, ${gx1} ${laneY} L ${gx2} ${laneY} C ${gx2 + d2} ${laneY}, ${x2 - d2} ${y2}, ${x2} ${y2}`,
      mx: (gx1 + gx2) / 2 + stagger, my: laneY,
    }
  }

  const segGeom = (c, keys, i) => {
    if (keys.length === 2 && directLanes.has(c.rule_id)) {
      return directPath(geom.pts[keys[0]], geom.pts[keys[1]], directLanes.get(c.rule_id), transitExtent)
    }
    return segPath(geom.pts[keys[i]], geom.pts[keys[i + 1]])
  }

  // Segment chips sit at their segment's midpoint; crossing segments
  // (the two diagonals of the same entry/transit rectangle) share the
  // exact midpoint, which stacks their chips — and, worse, their drag
  // handles — on top of each other, so a press grabs the wrong chain.
  // Nudge later chips sideways until clear of every earlier chip's
  // pill+handle span (the handle trails ~85px right of the anchor),
  // the same stagger idea directPath uses for its lanes. Only the
  // chip anchor moves; the segment path itself is untouched.
  const chipPosMap = useMemo(() => {
    const placed = []
    const m = new Map()
    for (const c of chains) {
      const keys = chainKeys(c)
      for (let i = 0; i < keys.length - 1; i++) {
        const p = segGeom(c, keys, i)
        if (!p) continue
        let mx = p.mx
        for (const off of [0, 96, -96, 192, -192, 288]) {
          mx = p.mx + off
          if (!placed.some(q => Math.abs(q.mx - mx) < 92 && Math.abs(q.my - p.my) < 30)) break
        }
        placed.push({ mx, my: p.my })
        m.set(`${c.rule_id}:${i}`, { mx, my: p.my })
      }
    }
    return m
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [chains, geom, directLanes, transitExtent])

  // Candidate path geometry: entry → candidate vias → group exit, reusing
  // the same anchors; direct candidates take a bypass lane below the
  // active direct chains.
  const candidatePaths = useMemo(() => {
    if (!showCandidates) return []
    return candidateChains.map(({ group, cand, color }, idx) => {
      const keys = [`n:${group.entry_node_id}`, ...(cand.via_node_ids || []).map(id => `n:${id}`), `x:${group.exit}`]
      const segs = []
      for (let i = 0; i < keys.length - 1; i++) {
        if (keys.length === 2 && transitExtent) {
          segs.push(directPath(geom.pts[keys[0]], geom.pts[keys[1]], transitExtent.bottom + 18 + (directLanes.size + idx) * 16, transitExtent))
        } else {
          segs.push(segPath(geom.pts[keys[i]], geom.pts[keys[i + 1]]))
        }
      }
      const chipSeg = segs[Math.min(1, segs.length - 1)] || null
      const mark = switchMarks[group.id]
      const showMark = mark && mark.from_chain === cand.id && mark.at && (Date.now() / 1000 - mark.at) < 86400
      return { group, cand, color, keys, segs, chipSeg, mark: showMark ? mark : null }
    })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [showCandidates, candidateChains, geom, transitExtent, directLanes, switchMarks])

  const [padExtra, setPadExtra] = useState(0)
  useEffect(() => {
    if (!transitExtent || geom.h === 0) {
      if (padExtra !== 0) setPadExtra(0)
      return
    }
    const laneYs = [...directLanes.values()]
    if (showCandidates) {
      candidateChains.forEach((_, idx) => laneYs.push(transitExtent.bottom + 18 + (directLanes.size + idx) * 16))
    }
    if (laneYs.length === 0) {
      if (padExtra !== 0) setPadExtra(0)
      return
    }
    const lastLane = Math.max(...laneYs)
    const contentH = geom.h - padExtra // cards are top-aligned: padding never moves them
    const want = Math.max(0, Math.ceil(lastLane + 14 - contentH))
    if (want !== padExtra) setPadExtra(want)
  }, [geom, transitExtent, directLanes, padExtra, showCandidates, candidateChains])

  // ---------------------------------------------------------------------
  // Canvas pan / zoom / reset (§7). Hit-testing for drops is separate and
  // screen-coordinate based (see hitTest below).
  // ---------------------------------------------------------------------
  const resetView = useCallback(() => setView({ x: 0, y: 0, k: 1 }), [])
  const zoomAt = useCallback((clientX, clientY, kRaw) => {
    const vp = viewportRef.current
    if (!vp) return
    const vr = vp.getBoundingClientRect()
    const v = viewRef.current
    const k = Math.min(1.5, Math.max(0.5, Math.round(kRaw * 10) / 10))
    if (k === v.k) return
    const lx = (clientX - vr.left - v.x) / v.k
    const ly = (clientY - vr.top - v.y) / v.k
    setView({ k, x: (clientX - vr.left) - k * lx, y: (clientY - vr.top) - k * ly })
  }, [])
  const zoomCenter = useCallback((dir) => {
    const vp = viewportRef.current
    if (!vp) return
    const vr = vp.getBoundingClientRect()
    zoomAt(vr.left + vr.width / 2, vr.top + vr.height / 2, viewRef.current.k + dir * 0.1)
  }, [zoomAt])

  useEffect(() => {
    const vp = viewportRef.current
    if (!vp) return
    const onWheel = (e) => {
      if (e.ctrlKey || e.metaKey) {
        e.preventDefault()
        zoomAt(e.clientX, e.clientY, viewRef.current.k + (e.deltaY < 0 ? 0.1 : -0.1))
      }
    }
    vp.addEventListener('wheel', onWheel, { passive: false })
    return () => vp.removeEventListener('wheel', onWheel)
  }, [zoomAt])

  const onViewportPointerDown = (e) => {
    if (!admin) return // user side: no drag handlers of any kind (§9.4)
    if (dragRef.current) return
    if (e.pointerType === 'mouse' && e.button !== 0) return
    const t = e.target
    if (t.closest && t.closest('[data-topo-card],[data-topo-chip],button,select,input,a')) return
    panRef.current = { sx: e.clientX, sy: e.clientY, vx: viewRef.current.x, vy: viewRef.current.y }
    try { viewportRef.current.setPointerCapture(e.pointerId) } catch { /* noop */ }
    setPanning(true)
  }
  const onViewportPointerMove = (e) => {
    const p = panRef.current
    if (!p) return
    setView(v => ({ ...v, x: p.vx + (e.clientX - p.sx), y: p.vy + (e.clientY - p.sy) }))
  }
  const endPan = () => { panRef.current = null; setPanning(false) }
  const onViewportDoubleClick = (e) => {
    const t = e.target
    if (t.closest && t.closest('[data-topo-card],[data-topo-chip],button,select,input,a')) return
    resetView()
  }
  const onViewportKeyDown = (e) => {
    if (e.target !== viewportRef.current) return
    if (e.key === '0') resetView()
    else if (e.key === '+' || e.key === '=') zoomCenter(1)
    else if (e.key === '-') zoomCenter(-1)
  }

  // ---------------------------------------------------------------------
  // Drag engine (§3.3, §9.1): one Pointer-Events path for mouse and touch,
  // 6px threshold before a press becomes a drag, Esc / blur cancels, and a
  // cancelled drag snaps back over 180ms without issuing any request.
  // ---------------------------------------------------------------------
  const cancelDrag = useCallback(() => {
    const d = dragRef.current
    if (!d) return
    const nd = { ...d, returning: true, target: null, verdict: null }
    dragRef.current = nd
    setDrag(nd)
    setTimeout(() => {
      if (dragRef.current === nd) { dragRef.current = null; setDrag(null) }
    }, 180)
  }, [])

  useEffect(() => {
    if (!drag) return
    const onKey = (e) => { if (e.key === 'Escape') cancelDrag() }
    const onBlur = () => cancelDrag()
    window.addEventListener('keydown', onKey)
    window.addEventListener('blur', onBlur)
    return () => { window.removeEventListener('keydown', onKey); window.removeEventListener('blur', onBlur) }
  }, [drag, cancelDrag])

  const hitTest = (clientX, clientY) => {
    const el = document.elementFromPoint(clientX, clientY)
    const host = el && el.closest ? el.closest('[data-topo-key]') : null
    if (!host) return null
    const ds = host.dataset
    return {
      key: ds.topoKey, kind: ds.topoKind,
      nodeId: ds.nodeId ? Number(ds.nodeId) : undefined,
      exit: ds.exit || undefined, host: ds.host || undefined,
    }
  }

  const bindingHas = (from, to) => {
    if (!bindings || bindings.length === 0) return true // no projection yet: let the server preview decide
    return bindings.some(b => {
      const f = b.from ?? b.from_node_id ?? b.upstream_node_id
      const t = b.to ?? b.to_node_id ?? b.downstream_node_id
      return Number(f) === Number(from) && Number(t) === Number(to)
    })
  }

  // Front-end pre-judgement for a segment drop (§4.2 / §3.2). The server
  // preview and the final submit remain authoritative.
  const segVerdict = (d, tgt) => {
    const chain = d.chain
    const leg = d.legIdx
    const vias = logicalVias(chain)
    const seq = [chain.entry_node_id, ...vias]
    const src = seq[leg]
    const group = chain.group_id ? groupByIdLocal.get(chain.group_id) : null
    const illegal = (reason) => ({ status: 'illegal', reason })
    const noop = () => ({ status: 'noop', reason: '当前 · 落回不变' })

    if (group) {
      // Group chains: the drop must land on another candidate's via at the
      // same leg position; the action is a manual switch, never a rewire.
      if (tgt.kind !== 'node' || tgt.nodeId === undefined) return illegal('不是本组候选，先在管理里添加')
      const id = tgt.nodeId
      if (vias[leg] === id) return noop()
      const cands = (group.chains || []).filter(x => !x.is_active && (x.via_node_ids || [])[leg] === id)
      if (!cands.length) return illegal('不是本组候选，先在管理里添加')
      const cand = cands.reduce((best, x) =>
        editDistance(x.via_node_ids || [], vias) < editDistance(best.via_node_ids || [], vias) ? x : best, cands[0])
      return {
        status: 'legal',
        payload: {
          kind: 'switch', chain, group, candidate: cand,
          candidateIndex: (group.chains || []).indexOf(cand), oldVias: vias,
        },
      }
    }

    if (tgt.kind === 'node' && tgt.nodeId !== undefined) {
      const id = tgt.nodeId
      if (leg < vias.length && vias[leg] === id) return noop()
      const pos = seq.indexOf(id)
      if (pos !== -1 && pos <= leg) return illegal('不能往回接，会成环')
      const node = nodeById.get(id)
      if (node && node.online === false) return illegal('离线 · 不可落')
      if (node && node.roles !== undefined && node.roles !== null && (node.roles & 2) === 0) return illegal('该节点未开放中转')
      if (Array.isArray(chain.owner_grants) && !chain.owner_grants.includes(id)) return illegal('该用户未授权此节点')
      if (!bindingHas(src, id)) return illegal('与上一跳没有绑定关系')
      let newVias
      if (pos > leg) {
        // Cross-jump: land on a later hop of the same chain, middle hops go.
        newVias = [...seq.slice(0, leg + 1), ...seq.slice(pos)].slice(1)
      } else if (leg >= vias.length) {
        newVias = [...vias, id] // last leg: insert before the exit
      } else {
        newVias = [...seq.slice(0, leg + 1), id, ...seq.slice(leg + 2)].slice(1)
      }
      return {
        status: 'legal',
        payload: { kind: 'rewire', chain, legIdx: leg, oldVias: vias, newVias, newExit: chain.exit, targetName: node?.name || `#${id}` },
      }
    }
    if (tgt.kind === 'exitPort' && tgt.exit) {
      if (tgt.exit === chain.exit && leg >= vias.length) return noop()
      return {
        status: 'legal',
        payload: { kind: 'rewire', chain, legIdx: leg, oldVias: vias, newVias: vias.slice(0, leg), newExit: tgt.exit, targetName: `出口 ${tgt.exit}` },
      }
    }
    if (tgt.kind === 'exitHost') {
      const xg = exits.find(x => x.host === tgt.host)
      if (xg && xg.ports.length === 1) {
        const only = xg.ports[0].exit
        if (only === chain.exit && leg >= vias.length) return noop()
        return {
          status: 'legal',
          payload: { kind: 'rewire', chain, legIdx: leg, oldVias: vias, newVias: vias.slice(0, leg), newExit: only, targetName: `出口 ${only}` },
        }
      }
      return illegal('点开卡片选具体端口')
    }
    return illegal('落到中转节点或出口上')
  }

  const createVerdict = (d, tgt) => {
    const illegal = (reason) => ({ status: 'illegal', reason })
    if (tgt.kind === 'node' && tgt.nodeId !== undefined) {
      const id = tgt.nodeId
      if (id === d.entryId) return illegal('不能落回入口')
      const node = nodeById.get(id)
      if (node && node.online === false) return illegal('离线 · 不可落')
      if (node && node.roles !== undefined && node.roles !== null && (node.roles & 2) === 0) return illegal('该节点未开放中转')
      if (!bindingHas(d.entryId, id)) return illegal('与该入口没有绑定关系')
      return { status: 'legal', payload: { entryId: d.entryId, viaId: id } }
    }
    if (tgt.kind === 'exitPort' && tgt.exit) {
      return { status: 'legal', payload: { entryId: d.entryId, exit: tgt.exit } }
    }
    if (tgt.kind === 'exitHost') {
      const xg = exits.find(x => x.host === tgt.host)
      if (xg && xg.ports.length === 1) return { status: 'legal', payload: { entryId: d.entryId, exit: xg.ports[0].exit } }
      return illegal('点开卡片选具体端口')
    }
    return illegal('落到中转或出口上')
  }

  const verdictFor = (d, tgt) => (d.kind === 'create' ? createVerdict(d, tgt) : segVerdict(d, tgt))

  // Verdicts for every card while a drag is active, so legal targets glow
  // as "droppable" and illegal ones dim with their reason ready.
  const verdictMap = useMemo(() => {
    const m = new Map()
    if (!drag?.active || drag.returning) return m
    const targets = []
    for (const it of [...entries, ...transits]) targets.push({ key: it.key, kind: 'node', nodeId: it.id })
    for (const xg of exits) {
      targets.push({ key: xg.key, kind: 'exitHost', host: xg.host })
      for (const p of xg.ports) targets.push({ key: `x:${p.exit}`, kind: 'exitPort', exit: p.exit })
    }
    for (const t of targets) m.set(t.key, verdictFor(drag, t))
    return m
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [drag, entries, transits, exits, bindings, nodeById, groupByIdLocal])

  const beginDrag = (e, info) => {
    if (!admin) return
    e.preventDefault()
    e.stopPropagation()
    try { e.currentTarget.setPointerCapture(e.pointerId) } catch { /* noop */ }
    const d = { ...info, startX: e.clientX, startY: e.clientY, x: e.clientX, y: e.clientY, active: false, target: null, verdict: null, returning: false }
    dragRef.current = d
    setDrag(d)
  }
  const moveDrag = (e) => {
    const d = dragRef.current
    if (!d || d.returning) return
    const nd = { ...d, x: e.clientX, y: e.clientY }
    if (!d.active && Math.hypot(e.clientX - d.startX, e.clientY - d.startY) < 6) {
      dragRef.current = nd
      setDrag(nd)
      return
    }
    nd.active = true
    nd.target = hitTest(e.clientX, e.clientY)
    nd.verdict = nd.target ? verdictFor(nd, nd.target) : null
    dragRef.current = nd
    setDrag(nd)
  }
  const endDrag = () => {
    const d = dragRef.current
    if (!d) return
    if (!d.active) { dragRef.current = null; setDrag(null); return } // a click: leave existing behaviour untouched
    const v = d.verdict
    if (v && v.status === 'legal') {
      dragRef.current = null
      setDrag(null)
      if (d.kind === 'seg') { if (onRewireDrop) onRewireDrop(v.payload) }
      else if (d.kind === 'create') { if (onCreateDrop) onCreateDrop(v.payload) }
    } else {
      cancelDrag()
    }
  }
  const dragHandlers = (info) => admin ? {
    onPointerDown: (e) => beginDrag(e, info),
    onPointerMove: moveDrag,
    onPointerUp: endDrag,
    onPointerCancel: () => cancelDrag(),
    onClick: (e) => e.stopPropagation(),
  } : {}

  // Which legs of a chain get a handle: group chains only on via legs (the
  // exit leg is fixed), plain chains on every leg when physically 1:1.
  const legHandle = (c, i) => {
    if (!admin) return null
    if (!chainDraggable(c)) return null
    const vias = logicalVias(c)
    if (c.group_id) return i < vias.length ? 'drag' : 'fixed-exit'
    return 'drag'
  }

  const cardVerdictStyle = (key) => {
    if (!drag?.active) return {}
    const v = verdictMap.get(key)
    if (!v) return {}
    const hovered = drag.target?.key === key
    if (v.status === 'legal') {
      return hovered
        ? { borderColor: '#34d399', borderStyle: 'solid', boxShadow: '0 0 0 2px rgba(52,211,153,.7), 0 0 16px rgba(52,211,153,.5)' }
        : { borderColor: 'var(--brand-from)', borderStyle: 'dashed' }
    }
    if (v.status === 'illegal') return { opacity: 0.42 }
    return { opacity: 0.55 }
  }
  const reasonLabel = (key) => {
    if (!drag?.active || drag.target?.key !== key) return null
    const v = verdictMap.get(key)
    if (!v || v.status === 'legal') return null
    return (
      <span className="absolute left-1/2 -translate-x-1/2 -top-7 z-20 whitespace-nowrap px-2 py-0.5 rounded-full bg-ink text-surface text-[11px] font-semibold pointer-events-none">
        {v.reason}
      </span>
    )
  }

  const handleBtn = (info, glyph, title) => (
    <button type="button" title={title} aria-label={title}
      {...dragHandlers(info)}
      className="relative z-20 flex items-center justify-center w-9 h-9 opacity-0 group-hover:opacity-100 focus:opacity-100 cursor-grab active:cursor-grabbing"
      style={{ touchAction: 'none' }}>
      <span className="flex items-center justify-center w-[26px] h-[26px] rounded-full border-[1.5px] border-[color:var(--brand-from)] bg-surface text-[color:var(--brand-from)] text-[13px] font-bold shadow-sm pointer-events-none">{glyph}</span>
    </button>
  )

  const renderColumn = (items, label, isEntry = false) => (
    <div className="flex flex-col gap-3 min-w-[150px] max-w-[220px] flex-1">
      <div className="text-[12px] font-bold text-ink-mut text-center tracking-wide">{label}</div>
      {items.map(it => {
        const off = it.online === false
        const active = hlNode === it.key
        return (
          <div key={it.key} data-topo-card data-topo-key={it.key} data-topo-kind="node" data-node-id={it.id}
            ref={el => { if (el) boxRefs.current.set(it.key, el); else boxRefs.current.delete(it.key) }}
            onClick={() => setHlNode(active ? null : it.key)}
            className={`group relative pointer-events-auto cursor-pointer rounded-[14px] border-[1.5px] px-3 py-2.5 bg-surface ${off ? 'border-rose-500/70' : active ? 'border-[color:var(--brand-from)]' : 'border-line hover:border-[color:var(--brand-from)]'} ${it.candidateOnly ? 'border-dashed' : ''}`}
            style={cardVerdictStyle(it.key)}>
            {reasonLabel(it.key)}
            <div className="flex items-center gap-1.5 min-w-0">
              <Flag cc={it.country} />
              <div className="text-[13.5px] font-semibold text-ink truncate" title={it.name}>{it.name}</div>
            </div>
            <div className={`text-xs font-semibold ${off ? 'text-rose-500' : it.candidateOnly ? 'text-ink-mut' : 'text-emerald-500'}`}>{it.sub || (off ? '离线' : '在线')}</div>
            {admin && isEntry && (
              <span className="absolute -right-[13px] top-1/2 -translate-y-1/2">
                {handleBtn({ kind: 'create', entryId: it.id, entryName: it.name }, '＋', '拖出新建规则')}
              </span>
            )}
          </div>
        )
      })}
    </div>
  )

  // Exit column: one merged card per host. A single-port host renders
  // exactly like the old per-exit card; a multi-port host names the host,
  // counts its ports, and — while selected — lists each port with its
  // chain count so the port-level attribution stays one click away.
  const renderExitColumn = (items, label) => (
    <div className="flex flex-col gap-3 min-w-[150px] max-w-[220px] flex-1">
      <div className="text-[12px] font-bold text-ink-mut text-center tracking-wide">{label}</div>
      {items.map(it => {
        const multi = it.ports.length > 1
        const open = hlNode === it.key || it.ports.some(p => hlNode === `x:${p.exit}`)
        const active = hlNode === it.key
        return (
          <div key={it.key} data-topo-card data-topo-key={it.key} data-topo-kind="exitHost" data-host={it.host}
            ref={el => { if (el) boxRefs.current.set(it.key, el); else boxRefs.current.delete(it.key) }}
            onClick={() => setHlNode(active ? null : it.key)}
            className={`group relative pointer-events-auto cursor-pointer rounded-[14px] border-[1.5px] px-3 py-2.5 bg-surface ${active ? 'border-[color:var(--brand-from)]' : 'border-line hover:border-[color:var(--brand-from)]'}`}
            style={cardVerdictStyle(it.key)}>
            {reasonLabel(it.key)}
            <div className="flex items-center gap-1.5 min-w-0">
              <Flag cc={it.country} />
              <div className="text-[13.5px] font-semibold text-ink truncate" title={multi ? it.host : it.ports[0].exit}>
                {multi ? it.host : it.ports[0].exit}
              </div>
            </div>
            <div className="text-xs font-semibold text-emerald-500">落地出口{multi ? ` · ${it.ports.length} 个端口` : ''}</div>
            {open && multi && (
              <div className="mt-1.5 flex flex-col gap-1">
                {it.ports.map(p => {
                  const pActive = hlNode === `x:${p.exit}`
                  return (
                    <button key={p.exit} type="button" data-topo-key={`x:${p.exit}`} data-topo-kind="exitPort" data-exit={p.exit}
                      onClick={(e) => { e.stopPropagation(); setHlNode(pActive ? null : `x:${p.exit}`) }}
                      className={`text-left text-[12px] font-mono px-2 py-1 rounded-lg border ${pActive ? 'border-[color:var(--brand-from)] text-[color:var(--brand-from)]' : 'border-line-soft text-ink-soft hover:border-[color:var(--brand-from)]'}`}
                      style={cardVerdictStyle(`x:${p.exit}`)}>
                      :{p.port} <span className="text-ink-mut">· {p.chains} 条链</span>
                    </button>
                  )
                })}
              </div>
            )}
          </div>
        )
      })}
    </div>
  )

  // Ghost geometry: source anchor (stage-local) and the cursor converted
  // into the same local frame for drawing; hit-testing above never uses
  // these numbers.
  const ghost = (() => {
    if (!drag?.active) return null
    let srcKey = null
    if (drag.kind === 'seg') {
      const keys = chainKeys(drag.chain)
      srcKey = keys[drag.legIdx]
    } else if (drag.kind === 'create') {
      srcKey = `n:${drag.entryId}`
    }
    const a = srcKey ? geom.pts[srcKey] : null
    if (!a) return null
    const vp = viewportRef.current
    if (!vp) return null
    const vr = vp.getBoundingClientRect()
    const v = viewRef.current
    const cx = drag.returning ? a.x + a.w : (drag.x - vr.left - v.x) / v.k
    const cy = drag.returning ? a.cy : (drag.y - vr.top - v.y) / v.k
    const p = segPath({ x: a.x, w: a.w, cy: a.cy }, { x: cx, w: 0, cy })
    return p ? { ...p, color: drag.kind === 'create' ? 'var(--brand-from)' : drag.chain.color } : null
  })()

  const dragStatusText = (() => {
    if (!drag?.active) return ''
    if (drag.kind === 'create') return `正在建规则 · 从「${drag.entryName || ''}」拖出 — 落到中转 = 预填一跳，落到出口 = 直连建规则 · Esc 取消`
    const base = `正在改链 · ${drag.chain.rule_name} 第 ${drag.legIdx + 1} 段`
    if (drag.verdict?.status === 'legal') return `${base} — 松手将先弹确认 · Esc 取消`
    if (drag.verdict) return `${base} — ${drag.verdict.reason} · Esc 取消`
    return `${base} — 拖到目标节点或出口上松手 · Esc 取消`
  })()

  // Temporary dashed line left on the graph while the create form is open.
  const tempGeom = (() => {
    if (!tempLine) return null
    const a = geom.pts[`n:${tempLine.entryId}`]
    const b = tempLine.viaId ? geom.pts[`n:${tempLine.viaId}`] : geom.pts[`x:${tempLine.exit}`]
    return segPath(a, b)
  })()

  return (
    <div ref={viewportRef} tabIndex={0}
      onPointerDown={onViewportPointerDown} onPointerMove={onViewportPointerMove}
      onPointerUp={endPan} onPointerCancel={endPan}
      onDoubleClick={onViewportDoubleClick} onKeyDown={onViewportKeyDown}
      className="relative mx-[22px] mb-5 rounded-2xl border-[1.5px] border-line-soft bg-raised/50 overflow-hidden outline-none"
      style={{ touchAction: drag ? 'none' : undefined, cursor: panning ? 'grabbing' : undefined }}>
      <div ref={stageRef} className="relative px-5 pt-4"
        style={{ transform: `translate(${view.x}px, ${view.y}px) scale(${view.k})`, transformOrigin: '0 0', paddingBottom: 16 + padExtra }}>
        <svg className="absolute inset-0 pointer-events-none" width={geom.w} height={geom.h} viewBox={`0 0 ${geom.w} ${geom.h}`}>
          {candidatePaths.map(({ group, cand, color, segs }) => segs.map((p, i) => p && (
            <path key={`cand-${group.id}-${cand.id}-${i}`} d={p.d} fill="none"
              stroke={cand.grade === 'down' ? '#f97066' : color}
              strokeWidth={1.5} strokeDasharray="4 5" opacity={0.55} strokeLinecap="round" />
          )))}
          {chains.map(c => {
            const keys = chainKeys(c)
            const dim = hlNode && !chainMatchesKey(c, hlNode)
            const isDragged = drag?.active && drag.kind === 'seg' && drag.chain.rule_id === c.rule_id
            const otherDim = drag?.active && drag.kind === 'seg' && !isDragged
            const flash = flashRuleId === c.rule_id
            return keys.slice(0, -1).map((k, i) => {
              const p = segGeom(c, keys, i)
              if (!p) return null
              const seg = (c.segments || [])[i]
              const down = seg?.grade === 'down'
              const isDraggedSeg = isDragged && i === drag.legIdx
              return (
                <path key={`${c.rule_id}-${i}`} d={p.d} fill="none"
                  stroke={down ? '#f97066' : c.color}
                  strokeWidth={widthFor(c) + (flash || isDragged ? 2 : 0)}
                  strokeDasharray={down ? '7 6' : undefined}
                  opacity={isDraggedSeg ? 0.22 : (dim || otherDim) ? 0.15 : flash ? 1 : 0.85} strokeLinecap="round" />
              )
            })
          })}
          {tempGeom && (
            <path d={tempGeom.d} fill="none" stroke="var(--brand-from)" strokeWidth={2} strokeDasharray="6 5" opacity={0.8} strokeLinecap="round" />
          )}
          {ghost && (
            <path d={ghost.d} fill="none" stroke={ghost.color} strokeWidth={2.5} strokeDasharray="7 6" opacity={0.9} strokeLinecap="round" />
          )}
        </svg>
        {/* segment quality chips (+ drag handles, admin only) */}
        {chains.map(c => {
          const keys = chainKeys(c)
          return keys.slice(0, -1).map((k, i) => {
            const p0 = segGeom(c, keys, i)
            const adj = chipPosMap.get(`${c.rule_id}:${i}`)
            const p = p0 && adj ? { ...p0, mx: adj.mx, my: adj.my } : p0
            const seg = (c.segments || [])[i]
            if (!p || !seg) return null
            const meta = gradeMeta(seg.grade)
            // Chip caliber: a segment with real samples shows its sampled
            // latency (segment-level trend value, not a whole-chain live
            // measurement); a segment known only from liveness shows its
            // grade word; anything else stays 未测.
            const GRADE_HEX = { smooth: '#34d399', normal: '#60a5fa', congested: '#fbbf24', down: '#f97066' }
            const hex = GRADE_HEX[seg.grade]
            const measured = seg.measured && seg.ewma_ms > 0
            const handle = legHandle(c, i)
            const isThisDrag = drag && drag.kind === 'seg' && drag.chain.rule_id === c.rule_id && drag.legIdx === i
            return (
              <div key={`chip-${c.rule_id}-${i}`} data-topo-chip className="group absolute"
                style={{ left: p.mx, top: p.my, transform: 'translate(-50%,-50%)', zIndex: 10 }}>
                <button type="button" title="看这一段的延迟趋势"
                  onClick={(e) => { e.stopPropagation(); onSegTrend && onSegTrend(c, i) }}
                  className="relative px-2 py-[2px] rounded-full border-[1.5px] bg-surface text-[11px] font-bold text-ink-soft cursor-pointer hover:brightness-110"
                  style={{ borderColor: seg.grade === 'down' ? '#c0453e' : hex, color: measured ? hex : undefined }}>
                  {showCandidates && c.group_id ? '主链 · ' : ''}{measured ? `${Math.round(seg.ewma_ms)} ms` : seg.known ? meta.label : '未测'}
                </button>
                {handle === 'drag' && (
                  <span className="absolute left-[calc(100%+2px)] top-1/2 -translate-y-1/2" style={isThisDrag ? { opacity: 1 } : undefined}>
                    {handleBtn({ kind: 'seg', chain: c, legIdx: i }, '⠿', '拖动改这一段的下游')}
                  </span>
                )}
                {handle === 'fixed-exit' && (
                  <span title="线路组出口固定"
                    className="absolute left-[calc(100%+6px)] top-1/2 -translate-y-1/2 flex items-center justify-center w-[26px] h-[26px] rounded-full border-[1.5px] border-line bg-surface text-ink-mut text-[13px] opacity-0 group-hover:opacity-60 cursor-not-allowed">⠿</span>
                )}
              </div>
            )
          })
        })}
        {/* candidate quality chips (display only, never draggable) */}
        {candidatePaths.map(({ group, cand, chipSeg, mark }) => chipSeg && (
          <div key={`candchip-${group.id}-${cand.id}`} className="absolute pointer-events-none"
            style={{ left: chipSeg.mx, top: chipSeg.my, transform: 'translate(-50%,-50%)', zIndex: 9 }}>
            <span className="px-2 py-[2px] rounded-full border-[1.5px] border-dashed border-line bg-surface text-[11px] font-bold text-ink-mut whitespace-nowrap">
              候选 · {cand.score === null || cand.score === undefined ? '未测' : `${cand.score} 分 ${gradeMeta(cand.grade).label}`}{cand.coarse ? ' · 粗评' : ''}
            </span>
            {mark && (
              <div className="text-center mt-1">
                <span className="px-1.5 py-[1px] rounded-full bg-line-soft text-ink-mut text-[10.5px] font-semibold whitespace-nowrap">
                  原主链 · {fmtHM(mark.at)} 切走
                </span>
              </div>
            )}
          </div>
        ))}
        {tempGeom && (
          <span className="absolute px-2 py-[2px] rounded-full border-[1.5px] border-dashed border-[color:var(--brand-from)] bg-surface text-[11px] font-bold text-[color:var(--brand-from)] pointer-events-none"
            style={{ left: tempGeom.mx, top: tempGeom.my, transform: 'translate(-50%,-50%)', zIndex: 9 }}>
            待创建 · 未保存
          </span>
        )}
        {/* pointer-events-none on the column layer: it spans the whole graph
            (including the bypass band), and must not swallow clicks meant for
            the segment chips underneath; the cards re-enable events. */}
        <div className="relative flex justify-between gap-6 pointer-events-none" style={{ zIndex: 1 }}>
          {renderColumn(entries, '入口', true)}
          {renderColumn(transits, '中转')}
          {renderExitColumn(exits, '出口')}
        </div>
        {chains.length === 0 && <div className="relative text-center text-[13px] text-ink-mut py-6">暂无链路</div>}
      </div>
      {drag?.active && (
        <div className="absolute top-2 left-1/2 -translate-x-1/2 z-30 px-3 py-1.5 rounded-full bg-ink text-surface text-[12.5px] font-semibold shadow-lg pointer-events-none whitespace-nowrap max-w-[92%] overflow-hidden text-ellipsis">
          {dragStatusText}
        </div>
      )}
      <div className="absolute right-3 bottom-3 z-30 flex items-center gap-1.5">
        <button type="button" className="btn-secondary text-xs !px-2" onClick={() => zoomCenter(-1)} aria-label="缩小">−</button>
        <span className="text-[12px] font-semibold text-ink-mut min-w-[42px] text-center">{Math.round(view.k * 100)}%</span>
        <button type="button" className="btn-secondary text-xs !px-2" onClick={() => zoomCenter(1)} aria-label="放大">＋</button>
        <button type="button" className="btn-secondary text-xs" onClick={resetView}>复位</button>
      </div>
    </div>
  )
}
