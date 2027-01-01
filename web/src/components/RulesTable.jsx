import { useState, useRef, useEffect } from 'react'
import { Link } from 'react-router-dom'
import { Badge, ProtoBadge, SensText, CopyText, Tooltip, ExitKindBadge, Spinner, NodeTypeIcon, activateProps, RuleTrafficLines } from './ui'
import { useCopyFmt, useToast } from './Layout'
import { fmtBytes, fmtDate, isExpired, expiryBadge } from '../lib/fmt'
import { buildRelayDisplayName } from '../lib/landing'
import { formatRelayCopyText, formatRuleCopyText, relayExpiryFromMap } from '../lib/relayCopy'
import { createLimiter } from '../lib/limiter'
import { useIsMobile } from '../lib/useIsMobile'
import { useRuleSpeedValue, fmtSpeed } from '../lib/useSpeed'
import { HealthDot } from './HealthDot'
import { QRCodeButton } from './QRCodeModal'

// Cap concurrent connectivity probes so "test all" doesn't fire one request per
// rule at once (each fans out to every hop on the server side).
const probeLimit = createLimiter(6)

const LG_GRADE_LABEL = { smooth: '顺畅', normal: '一般', congested: '拥挤', down: '不通', unknown: '未测' }
const LG_GRADE_COLOR = { smooth: 'green', normal: 'blue', congested: 'amber', down: 'red', unknown: 'gray' }

// LineGroupBadge is the rule-row line-group marker (design §8.3): mode +
// active grade + candidate count, deep-linking into the topology page.
function LineGroupBadge({ lg, admin }) {
  if (!lg) return null
  return (
    <Link to={`${admin ? '/topology' : '/my/topology'}?group=${lg.id}`}
      onClick={e => e.stopPropagation()}
      title="打开网络拓扑中的线路组">
      <Badge color={LG_GRADE_COLOR[lg.active_grade] || 'gray'} className="whitespace-nowrap">
        {lg.mode === 'auto' ? '自动' : '锁定'} · {LG_GRADE_LABEL[lg.active_grade] || '未测'} · {lg.candidate_count} 条{lg.drift ? ' · 已暂停' : ''}
      </Badge>
    </Link>
  )
}
const VIRTUAL_THRESHOLD = 80
const VIRTUAL_OVERSCAN = 12

function useRowWindow(enabled, count, estimate) {
  const anchorRef = useRef(null)
  const [win, setWin] = useState({ start: 0, end: count })
  useEffect(() => {
    if (!enabled) return undefined
    const root = anchorRef.current?.closest('.table-scroll')
    if (!root) return undefined
    let raf = 0
    const measure = () => {
      const height = root.clientHeight || estimate
      const start = Math.max(0, Math.floor(root.scrollTop / estimate) - VIRTUAL_OVERSCAN)
      const end = Math.min(count, start + Math.ceil(height / estimate) + VIRTUAL_OVERSCAN * 2)
      setWin(prev => (prev.start === start && prev.end === end ? prev : { start, end }))
    }
    const onScroll = () => {
      cancelAnimationFrame(raf)
      raf = requestAnimationFrame(measure)
    }
    measure()
    root.addEventListener('scroll', onScroll, { passive: true })
    const ro = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(onScroll) : null
    ro?.observe(root)
    return () => {
      cancelAnimationFrame(raf)
      root.removeEventListener('scroll', onScroll)
      ro?.disconnect()
    }
  }, [enabled, count, estimate])
  if (!enabled) return { anchorRef, start: 0, end: count, padTop: 0, padBottom: 0 }
  return {
    anchorRef,
    start: win.start,
    end: win.end,
    padTop: win.start * estimate,
    padBottom: Math.max(0, count - win.end) * estimate,
  }
}

function probeViewFromPayload(d) {
  if (d?.hops?.length) {
    const parts = d.hops.map(h => h.error ? 'x' : h.latency_ms + 'ms')
    const joined = parts.join(' → ')
    if (d.ok) {
      const label = d.hops.length > 1 ? joined + ' = ' + d.latency_ms + 'ms' : d.latency_ms + 'ms'
      return { state: 'ok', latencyMs: d.latency_ms || 0, label, tip: joined + ' = ' + d.latency_ms + 'ms' }
    }
    return { state: 'fail', latencyMs: null, label: joined, tip: joined }
  }
  if (d?.ok) return { state: 'ok', latencyMs: d.latency_ms || 0, label: (d.latency_ms || 0) + 'ms', tip: '' }
  return { state: 'fail', latencyMs: null, label: d?.error || '不通', tip: '' }
}

/* Shared rule table for both the admin (`/rules`) and user (`/my/rules`) lists.
   variant drives the columns that differ: admin shows id/owner and links to a
   detail page; my shows traffic. Everything else — name, node, proto, entry,
   exit, sorting, alignment — is identical so the two pages stay in lockstep. */

const exitOf = (r) => (r.exit_host && r.exit_port ? `${r.exit_host}:${r.exit_port}` : '')

/* Geometric triangles render as plain text glyphs; the arrow characters
   (↑↓↕) get emoji-styled on some platforms, which breaks column alignment. */
function SortArrow({ dir }) {
  return (
    <span className="inline-flex flex-col leading-[0.55] text-[9px] ml-1">
      <span className={dir === 'asc' ? 'text-[color:var(--brand-from)]' : 'text-ink-mut opacity-50'}>▲</span>
      <span className={dir === 'desc' ? 'text-[color:var(--brand-from)]' : 'text-ink-mut opacity-50'}>▼</span>
    </span>
  )
}

function SortableTh({ col, sort, cycleSort, children, align = 'left' }) {
  const active = sort.col === col
  return (
    <th aria-sort={active ? (sort.dir === 'asc' ? 'ascending' : 'descending') : 'none'}>
      <button type="button" onClick={() => cycleSort(col)}
        className={`th-sort-btn ${align === 'right' ? 'w-full justify-end' : ''}`}>
        {children}<SortArrow dir={active ? sort.dir : null} />
      </button>
    </th>
  )
}

export function RulesTable({ rules, nodeMap, blurred, variant = 'my', onDelete, onEdit, onCopy, onToggle, onRowClick, probeAllTrigger, landingExpiry, copyUsername = '' }) {
  const isAdmin = variant === 'admin'
  const isMobile = useIsMobile()
  const [sort, setSort] = useState({ col: null, dir: null })
  const { copyFmt } = useCopyFmt()
  const toast = useToast()

  const ownerForCopy = (r) => r.owner_name || copyUsername || ''

  // QR always uses raw URI (not YAML) for client scanners.
  const ruleQRText = (r) => formatRuleCopyText(r, {
    username: ownerForCopy(r),
    expiryMap: landingExpiry,
    asYaml: false,
  })

  const renderLandingExpiry = (r) => {
    // Prefer server field (user_landing_exits); map is fallback for older payloads.
    const ts = (r.landing_expires_at > 0)
      ? r.landing_expires_at
      : (landingExpiry ? landingExpiry.get(exitOf(r)) : 0)
    if (!ts || ts <= 0) return null
    const badge = expiryBadge(ts)
    if (!badge) return null
    return <Badge color={badge.color} className="ml-1 whitespace-nowrap">{badge.label}</Badge>
  }

  const cycleSort = (col) => {
    setSort(s => {
      if (s.col !== col) return { col, dir: 'asc' }
      if (s.dir === 'asc') return { col, dir: 'desc' }
      return { col: null, dir: null }
    })
  }

  const sorted = !sort.col ? rules : [...rules].sort((a, b) => {
    if (sort.col === 'traffic') {
      const d = (a.exit_bytes || 0) - (b.exit_bytes || 0)
      return sort.dir === 'asc' ? d : -d
    }
    const va = sort.col === 'node' ? (nodeMap[a.node_id]?.name || '') : (a.owner_name || '')
    const vb = sort.col === 'node' ? (nodeMap[b.node_id]?.name || '') : (b.owner_name || '')
    const c = va.localeCompare(vb)
    return sort.dir === 'asc' ? c : -c
  })

  const [probeSeeds, setProbeSeeds] = useState({})
  useEffect(() => {
    if (!probeAllTrigger) return undefined
    let cancel = false
    // Probe the filtered list the page passed in, including rows that are
    // not mounted while the table is virtualized.
    for (const rule of rules) {
      const id = rule.id
      probeLimit(() => fetch(`/api/probe-chain?rule_id=${id}`).then(res => res.json()))
        .then(d => { if (!cancel) setProbeSeeds(prev => ({ ...prev, [id]: probeViewFromPayload(d) })) })
        .catch(() => { if (!cancel) setProbeSeeds(prev => ({ ...prev, [id]: { state: 'fail', latencyMs: null, label: '失败', tip: '' } })) })
    }
    return () => { cancel = true }
  }, [probeAllTrigger])

  const estimate = isMobile ? 108 : (isAdmin ? 72 : 56)
  const virtual = sorted.length > VIRTUAL_THRESHOLD
  const rowWin = useRowWindow(virtual, sorted.length, estimate)
  const visible = virtual ? sorted.slice(rowWin.start, rowWin.end) : sorted
  const colSpan = isAdmin ? 10 : 6

  if (isMobile) return renderCards()

  return (
    <table className="tbl" ref={rowWin.anchorRef}>
      <thead>
        <tr>
          {isAdmin && <th className="w-12">ID</th>}
          <th>名称</th>
          <SortableTh col="node" sort={sort} cycleSort={cycleSort}>节点</SortableTh>
          {isAdmin && <th>入口 / 出口</th>}
          <th>协议</th>
          {isAdmin && (
            <SortableTh col="owner" sort={sort} cycleSort={cycleSort}>所有者</SortableTh>
          )}
          <th>备注</th>
          {isAdmin && <th className="whitespace-nowrap">网速</th>}
          <SortableTh col="traffic" sort={sort} cycleSort={cycleSort} align="right">上下行</SortableTh>
          <th className="text-right">操作</th>
        </tr>
      </thead>
      <tbody>
        {virtual && rowWin.padTop > 0 && (
          <tr aria-hidden="true"><td colSpan={colSpan} style={{ height: rowWin.padTop, padding: 0, border: 0 }} /></tr>
        )}
        {visible.map(r => {
          const node = nodeMap[r.node_id]
          return (
            <tr key={r.id}
              className={onRowClick ? 'cursor-pointer focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-[color:var(--brand-from)]' : ''}
              {...(onRowClick ? activateProps(() => onRowClick(r)) : {})}>
              {isAdmin && <td className="font-mono text-xs text-ink-mut">#{r.id}</td>}
              <td className="font-semibold">
                <span className="inline-flex items-center gap-1.5">
                  {r.name}
                  {r.disabled && <Badge color="amber">停用</Badge>}
                  <LineGroupBadge lg={r.line_group} admin={isAdmin} />
                </span>
              </td>
              <td>
                <span className="inline-flex items-center gap-1.5 font-mono text-ink-soft">
                  <HealthDot online={node?.online} disabled={!!node?.disabled} showLabel={false} />
                  <NodeTypeIcon type={node?.node_type} />{node?.name || `#${r.node_id}`}
                  {!isAdmin && r.via_node_ids?.length > 0 && <span className="text-ink-mut text-[11px] font-sans">+{r.via_node_ids.length}层</span>}
                </span>
              </td>
              {isAdmin && (
              <td className="font-mono text-xs !whitespace-normal">
                <div className="inline-block" onClick={e => e.stopPropagation()}>
                  {(() => {
                    // Entry shows the node's name:port (never the raw ip/host);
                    // the copy still carries the real host:port so a client can
                    // dial it. A dual-stack rule lists v4 and v6 separately —
                    // same display, different copied endpoint.
                    const nodeLabel = node?.name || `#${r.node_id}`
                    const shown = r.entry_listen_port ? `${nodeLabel}:${r.entry_listen_port}` : nodeLabel
                    return (
                      <>
                        <div className="flex items-center gap-1.5 mb-1">
                          <Badge color="gray">{r.entry_v6 ? '入口v4' : '入口'}</Badge>
                          {r.entry ? <CopyText text={r.entry}><span className="font-sans">{shown}</span></CopyText> : '--'}
                        </div>
                        {r.entry_v6 && (
                          <div className="flex items-center gap-1.5 mb-1">
                            <Badge color="gray">入口v6</Badge>
                            <CopyText text={r.entry_v6}><span className="font-sans">{shown}</span></CopyText>
                          </div>
                        )}
                      </>
                    )
                  })()}
                  {(() => {
                    const exitLabel = !isAdmin && r.exit_kind === 'landing' && r.landing_name
                      ? <span className="font-sans">{r.landing_name}{renderLandingExpiry(r)}</span>
                      : <SensText blurred={blurred}>{exitOf(r) || '--'}</SensText>
                    const proxyRow = (uri, tag) => {
	                      // List label stays landing name; clipboard uses 用户名-规则名-到期.
                      // Expiry = 用户下发落地到期 (landing_expires_at / user_landing_exits).
                      const expiresAt = (r.landing_expires_at > 0)
                        ? r.landing_expires_at
                        : relayExpiryFromMap(landingExpiry, r.exit_host, r.exit_port)
                      const baseName = buildRelayDisplayName({
                        username: ownerForCopy(r),
                        ruleName: r.name || '',
                        expiresAt,
                      })
                      const displayName = tag === 'v6' && baseName ? `${baseName}-v6` : (baseName || undefined)
                      const text = formatRelayCopyText(uri, {
                        username: ownerForCopy(r),
                        ruleName: r.name || '',
                        expiresAt,
                        asYaml: copyFmt === 'yaml',
                        displayName,
                      })
                      return (
                        <div className="flex items-center gap-1.5 flex-wrap text-ink-soft">
                          <ExitKindBadge kind={r.exit_kind} protocol={r.landing_protocol} />
                          {tag && <span className="text-[10px] font-semibold text-ink-mut">{tag}</span>}
                          <CopyText text={text || uri}>{exitLabel}</CopyText>
                        </div>
                      )
                    }
                    if (r.relay_uri && r.relay_uri_v6) {
                      return <>{proxyRow(r.relay_uri, 'v4')}{proxyRow(r.relay_uri_v6, 'v6')}</>
                    }
                    if (r.relay_uri) return proxyRow(r.relay_uri, null)
                    return (
                      <div className="flex items-center gap-1.5 flex-wrap text-ink-soft">
                        <ExitKindBadge kind={r.exit_kind} protocol={r.landing_protocol} />
                        {exitLabel}
                      </div>
                    )
                  })()}
                </div>
              </td>
              )}
              <td><ProtoBadge proto={r.proto} /></td>
              {isAdmin && <td className="text-ink-soft">{r.owner_name || '--'}</td>}
              <td className="text-xs text-ink-soft">
                {r.comment
                  ? r.comment.length > 8
                    ? <Tooltip content={r.comment}><span className="cursor-help">{r.comment.slice(0, 8)}…</span></Tooltip>
                    : r.comment
                  : <span className="text-ink-mut">-</span>}
              </td>
              {isAdmin && (
              <td className="font-mono text-xs whitespace-nowrap">
                <RuleSpeedCell ruleId={r.id} />
              </td>
              )}
              <td className="text-right"><RuleTrafficLines rule={r} /></td>
              <td className="text-right whitespace-nowrap">
                <div className="inline-flex gap-2 justify-end items-center" onClick={e => e.stopPropagation()}>
                  <ProbeIconButton ruleId={r.id} seed={probeSeeds[r.id]} />
                  {/* Users import a subscription. The admin list keeps one-tap scan. */}
                  {isAdmin && <QRCodeButton text={ruleQRText(r)} toast={toast} />}
                  <MoreMenu items={[
                    onEdit && { label: '编辑', onClick: () => onEdit(r) },
                    onCopy && { label: '复制', onClick: () => onCopy(r) },
                    onToggle && { label: r.disabled ? '启用' : '停用', onClick: () => onToggle(r) },
                    { label: '删除', onClick: () => onDelete(r), danger: true },
                  ].filter(Boolean)} />
                </div>
              </td>
            </tr>
          )
        })}
        {virtual && rowWin.padBottom > 0 && (
          <tr aria-hidden="true"><td colSpan={colSpan} style={{ height: rowWin.padBottom, padding: 0, border: 0 }} /></tr>
        )}
      </tbody>
    </table>
  )

  function renderCards() {
    return (
    <div ref={rowWin.anchorRef}>
      {virtual && rowWin.padTop > 0 && <div aria-hidden="true" style={{ height: rowWin.padTop }} />}
      {visible.map(r => {
        const node = nodeMap[r.node_id]
        return (
          <div key={r.id} className={`mobile-card ${onRowClick ? 'cursor-pointer' : ''}`}
            {...(onRowClick ? activateProps(() => onRowClick(r)) : {})}>
            <div className="flex items-center justify-between mb-1">
              <span className="font-semibold text-[14px] inline-flex items-center gap-1.5">{r.name}{r.disabled && <Badge color="amber">停用</Badge>}<LineGroupBadge lg={r.line_group} admin={isAdmin} /></span>
              <div className="flex items-center gap-2" onClick={e => e.stopPropagation()}>
                <ProbeIconButton ruleId={r.id} seed={probeSeeds[r.id]} />
                {isAdmin && <QRCodeButton text={ruleQRText(r)} toast={toast} />}
                <ProtoBadge proto={r.proto} />
              </div>
            </div>
            <div className="flex items-center gap-2 text-xs text-ink-soft mb-1.5 flex-wrap">
              <span className="inline-flex items-center gap-1 font-mono">
                <HealthDot online={node?.online} disabled={!!node?.disabled} showLabel={false} />
                <NodeTypeIcon type={node?.node_type} />{node?.name || `#${r.node_id}`}
                {!isAdmin && r.via_node_ids?.length > 0 && <span className="text-ink-mut text-[11px] font-sans">+{r.via_node_ids.length}层</span>}
              </span>
              {isAdmin && r.owner_name && <><span className="text-ink-mut">·</span><span>{r.owner_name}</span></>}
              {isAdmin && (
                <>
                  <span className="text-ink-mut">·</span>
                  <RuleSpeedCell ruleId={r.id} compact />
                </>
              )}
              <span className="text-ink-mut">·</span>
              <RuleTrafficLines rule={r} />
            </div>
            {isAdmin && (
            <div className="text-xs text-ink-mut truncate">
              <span className="font-sans">{r.entry ? (r.entry_listen_port ? `${node?.name || `#${r.node_id}`}:${r.entry_listen_port}` : (node?.name || `#${r.node_id}`)) : '--'}</span>
              <span className="mx-1.5">→</span>
              <span className="text-ink-soft font-mono">
                {!isAdmin && r.exit_kind === 'landing' && r.landing_name
                  ? <span className="font-sans">{r.landing_name}{renderLandingExpiry(r)}</span>
                  : <SensText blurred={blurred}>{exitOf(r) || '--'}</SensText>}
              </span>
            </div>
            )}
          </div>
        )
      })}
      {virtual && rowWin.padBottom > 0 && <div aria-hidden="true" style={{ height: rowWin.padBottom }} />}
    </div>
    )
  }
}

// Isolated live-rate cell: owns its own subscription so the surrounding list
// is untouched when speeds tick.
function RuleSpeedCell({ ruleId, compact = false }) {
  const sp = useRuleSpeedValue(ruleId)
  if (compact) {
    return <span className="font-mono text-emerald-600">↑{fmtSpeed(sp?.up)} ↓{fmtSpeed(sp?.down)}</span>
  }
  return (
    <span className="inline-flex items-center gap-1.5">
      <span className="text-emerald-600">↑{fmtSpeed(sp?.up)}</span>
      <span className="text-emerald-600">↓{fmtSpeed(sp?.down)}</span>
    </span>
  )
}

function ProbeIconButton({ ruleId, seed }) {
  const [state, setState] = useState('idle')
  const [label, setLabel] = useState('')
  const [tip, setTip] = useState('')
  const [latencyMs, setLatencyMs] = useState(null)
  useEffect(() => {
    if (!seed) return
    setState(seed.state || 'idle')
    setLabel(seed.label || '')
    setTip(seed.tip || '')
    setLatencyMs(seed.latencyMs ?? null)
  }, [seed])
  const probe = () => {
    setState('loading')
    probeLimit(() => fetch(`/api/probe-chain?rule_id=${ruleId}`).then(r => r.json())).then(d => {
      if (d.hops?.length) {
        const parts = d.hops.map(h => h.error ? 'x' : h.latency_ms + 'ms')
        const joined = parts.join(' → ')
        if (d.ok) {
          setState('ok')
          setLatencyMs(d.latency_ms || 0)
          setLabel(d.hops.length > 1 ? joined + ' = ' + d.latency_ms + 'ms' : d.latency_ms + 'ms')
          setTip(joined + ' = ' + d.latency_ms + 'ms')
        } else {
          setState('fail')
          setLatencyMs(null)
          setLabel(joined)
          setTip(joined)
        }
      } else if (d.ok) {
        setState('ok')
        setLatencyMs(d.latency_ms || 0)
        setLabel(d.latency_ms + 'ms')
        setTip('')
      } else {
        setState('fail')
        setLatencyMs(null)
        setLabel(d.error || '不通')
        setTip('')
      }
    }).catch(() => { setState('fail'); setLatencyMs(null); setLabel('失败'); setTip('') })
  }
  const probeOk = state === 'ok' ? true : state === 'fail' ? false : null
  return (
    <span className="inline-flex items-center gap-1">
      <button onClick={probe} disabled={state === 'loading'} title={tip || label || '测试连通性'}
        aria-label={label || '测试连通性'}
        className={`icon-btn ${state === 'ok' ? '!text-green-500 !border-green-500/30' : state === 'fail' ? '!text-red-400 !border-red-500/30' : ''}`}>
        {state === 'loading' ? <Spinner className="w-4 h-4" /> : <IconPulse />}
      </button>
      {state !== 'idle' && state !== 'loading' && (
        <HealthDot probeOk={probeOk} latencyMs={latencyMs} showLabel />
      )}
    </span>
  )
}

function MoreMenu({ items }) {
  const [open, setOpen] = useState(false)
  const [dropUp, setDropUp] = useState(false)
  const ref = useRef(null)
  const menuRef = useRef(null)
  useEffect(() => {
    if (!open) return
    const h = (e) => { if (ref.current && !ref.current.contains(e.target)) setOpen(false) }
    document.addEventListener('mousedown', h)
    return () => document.removeEventListener('mousedown', h)
  }, [open])
  useEffect(() => {
    if (!open || !menuRef.current) return
    const rect = menuRef.current.getBoundingClientRect()
    let maxBottom = window.innerHeight - 8
    for (let el = menuRef.current.parentElement; el; el = el.parentElement) {
      const s = getComputedStyle(el)
      if (s.overflow === 'hidden' || s.overflow === 'auto' || s.overflowY === 'hidden' || s.overflowY === 'auto') {
        maxBottom = Math.min(maxBottom, el.getBoundingClientRect().bottom - 8)
        break
      }
    }
    if (rect.bottom > maxBottom) setDropUp(true)
  }, [open])
  const toggle = () => { setDropUp(false); setOpen(o => !o) }
  const onMenuKey = (e) => { if (e.key === 'Escape') { e.stopPropagation(); setOpen(false) } }
  const pos = dropUp ? 'bottom-[calc(100%+4px)]' : 'top-[calc(100%+4px)]'
  return (
    <div ref={ref} className="relative">
      <button onClick={toggle} className="icon-btn" aria-label="更多操作" aria-haspopup="menu" aria-expanded={open}>
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2"><circle cx="12" cy="5" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="12" cy="19" r="1"/></svg>
      </button>
      {open && (
        <div ref={menuRef} role="menu" onKeyDown={onMenuKey}
          className={`absolute right-0 ${pos} z-50 min-w-[100px] bg-surface border border-line rounded-lg shadow-[0_8px_30px_-8px_rgba(0,0,0,0.5)] py-1`}>
          {items.map((item, i) => item.href ? (
            <Link key={i} to={item.href} role="menuitem" className="block px-3.5 py-2 text-[13px] text-ink hover:bg-raised transition-colors no-underline">{item.label}</Link>
          ) : (
            <button key={i} role="menuitem" onClick={() => { setOpen(false); item.onClick() }}
              className={`block w-full text-left px-3.5 py-2 text-[13px] transition-colors bg-transparent border-0 cursor-pointer ${item.danger ? 'link-danger hover:bg-rose-50 dark:hover:bg-rose-950/30' : 'text-ink hover:bg-raised'}`}>{item.label}</button>
          ))}
        </div>
      )}
    </div>
  )
}

const I = (d) => <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">{d}</svg>
function IconPulse() { return I(<path d="M22 12h-4l-3 9L9 3l-3 9H2" />) }
