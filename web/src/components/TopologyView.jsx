import { useState, useEffect, useCallback, useMemo, useRef, useLayoutEffect } from 'react'
import { useSearchParams } from 'react-router-dom'
import { api } from '../lib/api'
import { fmtBytes } from '../lib/fmt'
import { Badge, Empty, Loading } from './ui'
import { useIsMobile } from '../lib/useIsMobile'
import { LineGroupDrawer } from './LineGroupDrawer'
import SegTrendModal from './SegTrendModal'
import { ScoreChip, gradeMeta, fmtClock } from './lineGroupUi'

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

export default function TopologyView({ admin }) {
  const isMobile = useIsMobile()
  const [params, setParams] = useSearchParams()
  const [data, setData] = useState(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(true)
  const [filterBad, setFilterBad] = useState(false)
  const [userFilter, setUserFilter] = useState('')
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

  const load = useCallback(() => {
    setLoading(true)
    const q = admin && userFilter ? `?user_id=${userFilter}` : ''
    api.get(`${admin ? '/topology' : '/my/topology'}${q}`)
      .then(d => { setData(d); setError('') })
      .catch(e => setError(e.message))
      .finally(() => setLoading(false))
  }, [admin, userFilter])

  useEffect(() => { load() }, [load])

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
      out = out.filter(c => chainKeys(c).includes(hlNode))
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
          <div className="text-[13px] text-ink-mut">线色 = 链 · 线宽 = 今日流量 · 红虚线 = 不通 · 线上数字 = 段延迟（采样趋势，非整链实测） · 直连链走中转列下方通道 · 点服务器或链看详情</div>
          <span className="flex-1" />
          {admin && owners.length > 0 && (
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
          {!isMobile && (
            <button className="btn-secondary text-xs" onClick={() => setGraphOpen(!graphOpen)}>{graphOpen ? '收起' : '展开'}</button>
          )}
          <button className="btn-secondary text-xs" onClick={load}>刷新</button>
        </div>

        {(data.groups || []).length > 0 && (
          <div className="flex gap-2 flex-wrap px-[22px] pb-3">
            {(data.groups || []).map(g => {
              const chain = chains.find(c => c.group_id === g.id)
              return (
                <button key={g.id} onClick={() => setDrawerGroup(g.id)}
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
            onSelectChain={(rid) => setExpanded(expanded === rid ? null : rid)}
            onSegTrend={openSegTrend} />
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
                <div className="flex items-center gap-2.5 py-3 cursor-pointer flex-wrap" onClick={() => setExpanded(isOpen ? null : c.rule_id)}>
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
    </div>
  )
}

function chainKeys(c) {
  const keys = (c.hops || []).map(h => `n:${h.node_id}`)
  keys.push(`x:${c.exit}`)
  return keys
}

// TopoGraph renders the three-column SVG curve graph. Node boxes are real
// DOM elements (measured after layout); curves are drawn between measured
// anchor points so the graph stays correct at any width.
function TopoGraph({ chains, nodes, hlNode, setHlNode, onSelectChain, onSegTrend }) {
  const wrapRef = useRef(null)
  const boxRefs = useRef(new Map())
  const [geom, setGeom] = useState({ w: 0, h: 0, pts: {} })

  const nodeById = useMemo(() => new Map((nodes || []).map(n => [n.id, n])), [nodes])

  const { entries, transits, exits } = useMemo(() => {
    const e = new Map(), t = new Map(), x = new Map()
    for (const c of chains) {
      const hops = c.hops || []
      hops.forEach((h, i) => {
        const item = { key: `n:${h.node_id}`, id: h.node_id, name: h.name, online: h.online, sub: h.online === false ? '离线' : '在线' }
        if (i === 0) e.set(item.key, item)
        else t.set(item.key, item)
      })
      x.set(`x:${c.exit}`, { key: `x:${c.exit}`, name: c.exit, online: true, sub: '落地出口' })
    }
    return { entries: [...e.values()], transits: [...t.values()], exits: [...x.values()] }
  }, [chains])

  const measure = useCallback(() => {
    const wrap = wrapRef.current
    if (!wrap) return
    const wr = wrap.getBoundingClientRect()
    const pts = {}
    boxRefs.current.forEach((el, key) => {
      if (!el) return
      const r = el.getBoundingClientRect()
      pts[key] = { x: r.left - wr.left, y: r.top - wr.top, w: r.width, h: r.height, cx: r.left - wr.left + r.width / 2, cy: r.top - wr.top + r.height / 2 }
    })
    setGeom({ w: wr.width, h: wr.height, pts })
  }, [])

  useLayoutEffect(() => { measure() }, [measure, chains, entries, transits, exits])
  useEffect(() => {
    const onResize = () => measure()
    window.addEventListener('resize', onResize)
    const ro = typeof ResizeObserver !== 'undefined' && wrapRef.current ? new ResizeObserver(measure) : null
    if (ro && wrapRef.current) ro.observe(wrapRef.current)
    return () => { window.removeEventListener('resize', onResize); if (ro) ro.disconnect() }
  }, [measure])

  const maxBytes = Math.max(1, ...chains.map(c => c.today_bytes || 0))
  const widthFor = (b) => 1.5 + 5.5 * Math.sqrt((b || 0) / maxBytes)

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

  const [padExtra, setPadExtra] = useState(0)
  useEffect(() => {
    if (!transitExtent || directLanes.size === 0 || geom.h === 0) {
      if (padExtra !== 0) setPadExtra(0)
      return
    }
    const lastLane = Math.max(...directLanes.values())
    const contentH = geom.h - padExtra // cards are top-aligned: padding never moves them
    const want = Math.max(0, Math.ceil(lastLane + 14 - contentH))
    if (want !== padExtra) setPadExtra(want)
  }, [geom, transitExtent, directLanes, padExtra])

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

  const renderColumn = (items, label) => (
    <div className="flex flex-col gap-3 min-w-[150px] max-w-[220px] flex-1">
      <div className="text-[12px] font-bold text-ink-mut text-center tracking-wide">{label}</div>
      {items.map(it => {
        const off = it.online === false
        const active = hlNode === it.key
        return (
          <div key={it.key}
            ref={el => { if (el) boxRefs.current.set(it.key, el); else boxRefs.current.delete(it.key) }}
            onClick={() => setHlNode(active ? null : it.key)}
            className={`relative pointer-events-auto cursor-pointer rounded-[14px] border-[1.5px] px-3 py-2.5 bg-surface ${off ? 'border-rose-500/70' : active ? 'border-[color:var(--brand-from)]' : 'border-line hover:border-[color:var(--brand-from)]'}`}>
            <div className="text-[13.5px] font-semibold text-ink truncate" title={it.name}>{it.name}</div>
            <div className={`text-xs font-semibold ${off ? 'text-rose-500' : 'text-emerald-500'}`}>{it.sub || (off ? '离线' : '在线')}</div>
          </div>
        )
      })}
    </div>
  )

  return (
    <div ref={wrapRef} style={{ paddingBottom: 16 + padExtra }} className="relative mx-[22px] mb-5 rounded-2xl border-[1.5px] border-line-soft bg-raised/50 px-5 pt-4 overflow-hidden">
      <svg className="absolute inset-0 pointer-events-none" width={geom.w} height={geom.h} viewBox={`0 0 ${geom.w} ${geom.h}`}>
        {chains.map(c => {
          const keys = chainKeys(c)
          const dim = hlNode && !keys.includes(hlNode)
          return keys.slice(0, -1).map((k, i) => {
            const p = segGeom(c, keys, i)
            if (!p) return null
            const seg = (c.segments || [])[i]
            const down = seg?.grade === 'down'
            return (
              <path key={`${c.rule_id}-${i}`} d={p.d} fill="none"
                stroke={down ? '#f97066' : c.color}
                strokeWidth={widthFor(c.today_bytes)}
                strokeDasharray={down ? '7 6' : undefined}
                opacity={dim ? 0.15 : 0.85} strokeLinecap="round" />
            )
          })
        })}
      </svg>
      {/* segment quality chips */}
      {chains.map(c => {
        const keys = chainKeys(c)
        return keys.slice(0, -1).map((k, i) => {
          const p = segGeom(c, keys, i)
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
          return (
            <button key={`chip-${c.rule_id}-${i}`} type="button" title="看这一段的延迟趋势"
              onClick={(e) => { e.stopPropagation(); onSegTrend && onSegTrend(c, i) }}
              className="absolute px-2 py-[2px] rounded-full border-[1.5px] bg-surface text-[11px] font-bold text-ink-soft cursor-pointer hover:brightness-110"
              style={{ left: p.mx, top: p.my, transform: 'translate(-50%,-50%)', borderColor: seg.grade === 'down' ? '#c0453e' : hex, color: measured ? hex : undefined }}>
              {measured ? `${Math.round(seg.ewma_ms)} ms` : seg.known ? meta.label : '未测'}
            </button>
          )
        })
      })}
      {/* pointer-events-none on the column layer: it spans the whole graph
          (including the bypass band), and must not swallow clicks meant for
          the segment chips underneath; the cards re-enable events. */}
      <div className="relative flex justify-between gap-6 pointer-events-none">
        {renderColumn(entries, '入口')}
        {renderColumn(transits, '中转')}
        {renderColumn(exits, '出口')}
      </div>
      {chains.length === 0 && <div className="relative text-center text-[13px] text-ink-mut py-6">暂无链路</div>}
    </div>
  )
}
