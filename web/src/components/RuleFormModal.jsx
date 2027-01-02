import { useState, useEffect, Fragment } from 'react'
import { Modal, Select, ProbeButton, nodeStack, NodeTypeIcon } from './ui'
import { useToast } from './Layout'
import { tryParseURI } from '../lib/landing'
import { fmtDate } from '../lib/fmt'

const EMPTY = { node_id: '', owner_id: 0, name: '', proto: 'tcp', exit: '', exit_kind: 'custom', entry_port: '', comment: '', mode: 'kernel', via_node_ids: [] }

/* Shared create/edit form for forwarding rules, used by both the admin
   (`/rules`) and user (`/my/rules`) pages so create, edit and copy share one
   layout. The parent owns the API call via onSubmit(form) -> Promise (it knows
   create vs edit and admin vs user endpoint); this component only manages form
   state, the single/composite node grouping and validation. `initial` seeds the
   fields for edit/copy prefills and is re-applied every time the modal opens.

   When `landingNodes` is provided (the user side passes the merged landing-node
   list — admin-assigned plus the user's own browser-local URIs, even when
   empty), the exit row gains a 落地出口 / 自定义转发 toggle: landing mode picks
   a node's host:port from the list, custom mode takes a free-form host:port
   target that the node forwards to directly (plain port forwarding — no proxy
   protocol, no landing-exit quota). The user's proxy URIs never leave the
   browser, so the modal only deals in host:port here; the rules page
   resolves the relay URI client-side. Admin callers omit the prop and keep the
   plain host:port box. */
export function RuleFormModal({ open, onClose, title, submitLabel = '保存', nodes = [], landingNodes, bindings = [], initial, onSubmit, onAddProxyURI, showStack = true, users, pathPrefill = false }) {
  const [form, setForm] = useState(EMPTY)
  const [loading, setLoading] = useState(false)
  const toast = useToast()

  const landingEnabled = Array.isArray(landingNodes)

  useEffect(() => {
    if (!open) return
    const seed = { ...EMPTY, ...(initial || {}) }
    if (landingEnabled) {
      // The seeded exit decides the mode: an exit that matches one of the
      // landing nodes is a landing exit; any other non-empty exit is a
      // custom forward target and must echo back in custom mode (this also
      // covers a landing node that has since been removed — the server
      // classifies it "custom" too). A fresh create has no exit yet and
      // defaults to landing, as before.
      const exit = (seed.exit || '').trim()
      if (exit) {
        seed.exit_kind = landingNodes.some(n => `${n.host}:${n.port}` === exit) ? 'landing' : 'custom'
      } else if (!initial?.exit_kind) {
        seed.exit_kind = 'landing'
      }
    }
    setForm(seed)
  }, [open])

  const set = (k, v) => setForm(f => ({ ...f, [k]: v }))

  // Switching the exit mode keeps the typed value only when it belongs to
  // the mode being switched to: a landing host:port is a proxy endpoint, not
  // a raw forward target, and a custom target has no landing picker entry —
  // carrying either across would silently change what the rule dials.
  const pickExitKind = (kind) => setForm(f => {
    if (kind === f.exit_kind) return f
    const isLandingVal = (landingNodes || []).some(n => `${n.host}:${n.port}` === f.exit)
    const keep = !f.exit || isLandingVal === (kind === 'landing')
    return { ...f, exit_kind: kind, exit: keep ? f.exit : '' }
  })

  // Switching the entry invalidates any chosen middle-layer chain — the
  // binding graph downstream of the old entry has nothing to do with the
  // new one. This lives in the picker's own onChange rather than an effect
  // keyed on form.node_id: the seed effect above also assigns node_id (from
  // `initial`, together with its own via_node_ids) every time the modal
  // opens, and an effect can't tell that assignment apart from a real user
  // switch — it would wipe the edit prefill's chain right after seeding it.
  // Select fires onChange even when the clicked option is already selected,
  // and it emits string values while a seeded node_id may be a number — the
  // String() comparison keeps a same-entry reselect from clearing the chain.
  const pickEntry = (v) => setForm(f =>
    String(v) === String(f.node_id) ? f : { ...f, node_id: v, via_node_ids: [] })

  const handleExitBlur = () => {
    if (!landingEnabled || form.exit_kind !== 'custom') return
    const val = form.exit.trim()
    if (!val.includes('://')) return
    const node = tryParseURI(val)
    if (!node) return
    const hp = node.host.includes(':') ? `[${node.host}]:${node.port}` : `${node.host}:${node.port}`
    if (onAddProxyURI) onAddProxyURI(val)
    setForm(f => {
      const next = { ...f, exit_kind: 'landing', exit: hp }
      if (!f.comment.trim() && node.name) next.comment = node.name
      return next
    })
    toast(`已识别 ${node.protocol} 代理并保存`)
  }

  const submit = async (e) => {
    e.preventDefault()
    if (!form.node_id) { toast('请选择节点', 'error'); return }
    if (tailNoDirect) { toast(`节点 ${tailNode.name} 禁止直接转发，必须在其后选择线路层`, 'error'); return }
    if (landingEnabled && form.exit_kind === 'landing' && !form.exit) { toast('请选择出口节点', 'error'); return }
    if (form.exit_kind === 'custom') {
      const err = customExitError(form.exit)
      if (err) { toast(err, 'error'); return }
    }
    setLoading(true)
    try {
      await onSubmit(form)
    } catch (err) { toast(err.message, 'error') } finally { setLoading(false) }
  }

  // Select 的 label 必须是纯字符串（搜索过滤要 .toLowerCase()）：协议栈走文本前缀；
  // 单点/组合的区分走 options 的 icon 字段。节点倍率不参与账号计费，这里不显示。
  // showStack=false（用户端）时不暴露 v4/v6 能力标签，只显示线路名。
  const fmtStack = (n) => {
    if (showStack === false) return ''
    const { entryV4, entryV6, exitV6 } = nodeStack(n)
    const parts = [entryV4 && 'v4', entryV6 && 'v6'].filter(Boolean)
    let tag = parts.join('+')
    if (exitV6 !== entryV6) {
      const note = exitV6 ? '出口支持v6' : '出口不支持v6'
      tag = tag ? `${tag} ${note}` : note
    }
    return tag ? `[${tag}] ` : ''
  }
  const fmtRate = (n) => `${fmtStack(n)}${n.name}`
  // User side (showStack=false): no single/composite icons — only a plain name.
  const nodeOption = (n) => ({
    value: n.id,
    label: fmtRate(n),
    icon: showStack === false ? null : <NodeTypeIcon type={n.node_type} />,
  })
  // Only entry-role nodes can be the rule's entry — roles missing (nodes
  // reported by a server that predates the roles column) default to entry,
  // so old deployments keep working until an admin explicitly narrows roles.
  const entryNodes = nodes.filter(n => ((n.roles ?? 1) & 1) !== 0)
  // Admin: tabbed single/composite groups. User: one flat list of all lines.
  const entryOptions = entryNodes.map(nodeOption)
  const groups = showStack === false
    ? null
    : [
        { label: '单点', options: entryNodes.filter(n => n.node_type !== 'composite').map(nodeOption) },
        { label: '组合', options: entryNodes.filter(n => n.node_type === 'composite').map(nodeOption) },
      ]

  // Show protocol + node remark only — the real connection address is hidden
  // from the picker. The value stays host:port (the rule's exit target).
  const landingOptions = (landingNodes || []).map(n => {
    const label = `${n.protocol ? `[${n.protocol}] ` : ''}${n.name || '(未命名)'}${n.expires_at > 0 ? ` · ${fmtDate(n.expires_at)}` : ''}`
    // Add a colored dot icon based on expiry status
    let icon = null
    if (n.expires_at > 0) {
      const now = Math.floor(Date.now() / 1000)
      const daysLeft = (n.expires_at - now) / 86400
      const color = n.expires_at <= now ? '#9ca3af' : daysLeft > 3 ? '#22c55e' : '#ef4444'
      icon = <span style={{ display: 'inline-block', width: 8, height: 8, borderRadius: '50%', backgroundColor: color, flexShrink: 0 }} />
    }
    return { value: `${n.host}:${n.port}`, label, icon }
  })

  // Cascaded middle-layer picker: chain[i]'s candidates are the binding
  // graph's downstreams of chain[i-1] (chain[-1] = the entry), narrowed to
  // nodes we actually have (the my-side list is already the granted
  // intersection) with the via role, excluding the entry itself and any
  // node already on the chain. Missing roles default to "not a via node"
  // (the opposite default from entry) — an unrolled node shouldn't silently
  // become choosable as a middle hop. Candidates empty and nothing chosen
  // at a level means stop rendering further levels — "有框就有得选".
  const nodeById = Object.fromEntries(nodes.map(n => [n.id, n]))
  const viaChain = (form.via_node_ids || []).map(Number).filter(id => nodeById[id])
  const viaCandidates = (upstreamId, chainSoFar) =>
    bindings
      .filter(b => b.upstream_node_id === upstreamId)
      .map(b => nodeById[b.downstream_node_id])
      .filter(n => n && ((n.roles ?? 0) & 2) !== 0)
      .filter(n => n.id !== Number(form.node_id) && !chainSoFar.includes(n.id))
  const pickVia = (level, v) => setForm(f => {
    const next = (f.via_node_ids || []).slice(0, level)
    if (v) next.push(Number(v))
    return { ...f, via_node_ids: next }
  })
  const viaLevels = []
  if (form.node_id) {
    let upstream = Number(form.node_id)
    const soFar = []
    for (let level = 0; ; level++) {
      const chosen = viaChain[level]
      const cands = viaCandidates(upstream, soFar)
      if (!cands.length && !chosen) break
      // A no_direct_exit upstream can't terminate the chain here, so this
      // level loses its 直接转发 option and must pick a layer.
      viaLevels.push({ level, cands, chosen, mustVia: !!nodeById[upstream]?.no_direct_exit })
      if (!chosen) break
      soFar.push(chosen)
      upstream = chosen
    }
  }
  // Exit-capability hints follow the chain tail (the last via, or the entry
  // itself when the chain is empty) — the tail is the node that actually
  // dials the target, so its stack is what the outbound leg depends on.
  // The exit probe originates from the tail for the same reason: probing
  // entry → target would test a path the traffic never takes. A composite
  // tail is resolved to its own last hop server-side.
  const tailNode = viaChain.length ? nodeById[viaChain[viaChain.length - 1]] : nodeById[Number(form.node_id)]
  // The tail launches the exit segment, which a no_direct_exit node may never
  // do. The server enforces the same rule when deriving the chain; blocking
  // submit here just surfaces the error before the round trip.
  const tailNoDirect = !!tailNode?.no_direct_exit

  // Flatten a chain node into physical member names for display: a composite is
  // shown as its member nodes (the reference is what's stored/selected; the
  // preview unpacks it), a single node as itself. Composite children come from
  // the node payload's resolved `hops`.
  const flattenNode = (id) => {
    const n = nodeById[Number(id)]
    if (!n) return []
    if (n.node_type === 'composite' && n.hops?.length) {
      return n.hops.map(h => h.name || `#${h.node_id}`)
    }
    return [n.name]
  }
  const flatChainNames = form.node_id
    ? [...flattenNode(form.node_id), ...viaChain.flatMap(flattenNode)]
    : []

  return (
    <Modal open={open} onClose={onClose} title={title}>
      <form onSubmit={submit} className="space-y-[22px]">
        <div className="grid grid-cols-[120px_1fr] gap-6 items-center">
          <label className="fl">选择线路</label>
          <Select
            value={form.node_id}
            onChange={pickEntry}
            placeholder="-- 选择节点 --"
            searchable
            tabs={showStack !== false}
            groups={groups || undefined}
            options={groups ? undefined : entryOptions}
          />
          {pathPrefill && (
            <>
              <label className="fl"></label>
              <div className="text-xs text-ink-mut">路径由拓扑拖拽预填；协议、转发模式为表单默认，其余请按需填写。</div>
            </>
          )}
          {viaLevels.map(({ level, cands, chosen, mustVia }) => (
            <Fragment key={level}>
              <label className="fl">{level === 0 ? '线路层' : `线路层 ${level + 1}`}</label>
              <Select value={chosen ?? ''} onChange={v => pickVia(level, v)} placeholder={mustVia ? '-- 选择线路层 --' : '直接转发'}
                options={[...(mustVia ? [] : [{ value: '', label: '直接转发' }]), ...cands.map(nodeOption)]} />
            </Fragment>
          ))}
          {tailNoDirect && (
            <>
              <label className="fl"></label>
              <div className="text-xs text-red-600">
                {viaLevels.length && !viaLevels[viaLevels.length - 1].chosen
                  ? `节点「${tailNode.name}」禁止直接转发，必须选择线路层。`
                  : `节点「${tailNode.name}」禁止直接转发，但没有可级联的线路层，无法保存该链路。`}
              </div>
            </>
          )}
          {viaChain.length > 0 && (
            <>
              <label className="fl"></label>
              <div className="text-xs text-ink-mut">
                <span className="font-mono">
                  {[...flatChainNames, '目标'].filter(Boolean).join(' → ')}
                </span>
                <span className="ml-2">链路更长的规则占用更多全局转发名额</span>
              </div>
            </>
          )}
          {users && users.length > 0 && (
            <>
              <label className="fl">所属用户</label>
              <Select value={form.owner_id} onChange={v => set('owner_id', Number(v))} placeholder="-- 选择用户 --" searchable
                options={users.map(u => ({ value: u.id, label: u.username }))} />
            </>
          )}
          <label className="fl">名称</label>
          <input className="input-field" value={form.name} onChange={e => set('name', e.target.value)} required placeholder="规则名称" />
          <label className="fl">协议</label>
          <Select value={form.proto} onChange={v => set('proto', v)} style={{ maxWidth: 200 }}
            options={[{ value: 'tcp', label: 'TCP' }, { value: 'udp', label: 'UDP' }, { value: 'tcp+udp', label: 'TCP+UDP' }]} />
          {/* 模式作用于出口段（最后一跳 → 目标）：单点规则即唯一一跳；
              组合链路的节点间各跳模式由组合节点配置决定，这里只管出口段 */}
          {(() => {
            const selNode = nodes.find(n => String(n.id) === String(form.node_id))
            if (!selNode) return null
            // The mode field governs the outbound leg (tail → target): a
            // composite entry already has that split internally, and a via
            // chain extends it the same way, so either makes this the
            // "出口段" (vs. the whole rule) regardless of the entry's own type.
            const composite = tailNode?.node_type === 'composite' || viaChain.length > 0
            return (
              <>
                <label className="fl">{composite ? '出口段模式' : '转发模式'}</label>
                <div className="flex items-center gap-2.5 flex-wrap">
                  <Select value={form.mode || 'kernel'} onChange={v => set('mode', v)} style={{ width: 160 }}
                    options={[{ value: 'kernel', label: '内核态' }, { value: 'userspace', label: '用户态' }]} />
                  <span className="text-xs text-ink-mut">
                    {composite
                      ? '仅作用于最后一跳 → 目标。线路稳定、低丢包时用内核态（性能更好）；跨境或网络不稳定、丢包高时用用户态（更抗抖动）。用户态仅 TCP，UDP 自动走内核态'
                      : '线路稳定、低丢包时用内核态（性能更好，支持 TCP/UDP）；跨境或网络不稳定、丢包高时用用户态（更抗抖动，仅 TCP，UDP 自动走内核态）'}
                  </span>
                </div>
              </>
            )
          })()}
          <label className="fl">端口设置 <span className="text-ink-mut font-normal text-xs">(可选)</span></label>
          <input className="input-field font-mono" type="number" min="1" max="65535" value={form.entry_port} onChange={e => set('entry_port', e.target.value)}
            placeholder="留空自动分配" style={{ maxWidth: 200 }} />

          {landingEnabled ? (
            <>
              <label className="fl">落地IP</label>
              <div className="space-y-2.5">
                <div className="inline-flex rounded-lg border-[1.5px] border-line overflow-hidden" role="group" aria-label="出口类型">
                  {[{ v: 'landing', t: '落地出口' }, { v: 'custom', t: '自定义转发' }].map(o => (
                    <button key={o.v} type="button" aria-pressed={form.exit_kind === o.v} onClick={() => pickExitKind(o.v)}
                      className={`text-xs px-3 py-1.5 transition-colors ${form.exit_kind === o.v ? 'bg-[color:var(--brand-from)] text-white font-semibold' : 'bg-surface text-ink-soft hover:text-ink'}`}>
                      {o.t}
                    </button>
                  ))}
                </div>
                {form.exit_kind === 'landing' ? (
                  <div className="flex items-center gap-3">
                    {landingOptions.length ? (
                      <Select value={form.exit} onChange={v => set('exit', v)} placeholder="-- 选择落地IP --" searchable options={landingOptions} className="flex-1" />
                    ) : (
                      <div className="text-xs text-ink-mut flex-1">尚无可用落地IP，请联系管理员分配落地节点或订阅来源；或切换到「自定义转发」直接填目标地址。</div>
                    )}
                    <ProbeButton
                      target={form.exit}
                      nodeId={tailNode?.id ?? form.node_id}
                      disabled={!form.node_id || !form.exit}
                      disabledTitle={!form.node_id ? '请先选择线路' : '请先选择落地IP'}
                    />
                  </div>
                ) : (
                  <>
                    <div className="flex items-center gap-3">
                      <input className="input-field font-mono flex-1 min-w-0" value={form.exit} onChange={e => set('exit', e.target.value)} onBlur={handleExitBlur} required placeholder="目标 host:port，如 1.2.3.4:51820" />
                      <ProbeButton
                        target={form.exit}
                        nodeId={tailNode?.id ?? form.node_id}
                        disabled={!form.node_id || !form.exit}
                        disabledTitle={!form.node_id ? '请先选择线路' : '请先填写转发目标 host:port'}
                      />
                    </div>
                    <div className="text-xs text-ink-mut">线路节点直接把流量转发到这个地址（纯端口转发，不走代理协议），不扣落地出口配额。</div>
                  </>
                )}
              </div>
            </>
          ) : (
            <>
              <label className="fl">落地IP</label>
              <div className="flex items-center gap-3">
                <input className="input-field font-mono flex-1" value={form.exit} onChange={e => set('exit', e.target.value)} required placeholder="host:port" />
                <ProbeButton
                  target={form.exit}
                  nodeId={tailNode?.id ?? form.node_id}
                  disabled={!form.node_id || !form.exit}
                  disabledTitle={!form.node_id ? '请先选择线路' : '请先填写落地 host:port'}
                />
              </div>
            </>
          )}

          <label className="fl">备注 <span className="text-ink-mut font-normal text-xs">(可选)</span></label>
          <input className="input-field" value={form.comment} onChange={e => set('comment', e.target.value)} placeholder="备注" />
        </div>
        <div className="flex items-center justify-end gap-3 pt-4 border-t border-line-soft">
          <button type="button" onClick={onClose} className="btn-secondary">取消</button>
          <button type="submit" disabled={loading} className="btn-primary">{submitLabel}</button>
        </div>
      </form>
    </Modal>
  )
}

/* Client mirror of the server's parseExit (internal/server/shared.go) plus
   resolver.PlausibleHostname: a custom exit must be host:port with a literal
   IP or a plausible hostname and a port in 1-65535; a bare IPv6 literal needs
   brackets. This only saves a round trip — the server re-checks the same
   rules and stays authoritative. Returns an error string, or null when valid.
   A pasted proxy URI (contains "://") passes here: handleExitBlur converts it
   into a landing exit, and anything left over is the server's call. */
function customExitError(raw) {
  const val = (raw || '').trim()
  if (!val) return '请填写转发目标 host:port'
  if (val.includes('://')) return null
  let host, portStr
  if (val.startsWith('[')) {
    const close = val.indexOf(']')
    if (close < 0 || val[close + 1] !== ':') return 'IPv6 地址需要用方括号包裹，例如 [::1]:1080'
    host = val.slice(1, close)
    portStr = val.slice(close + 2)
  } else {
    const colons = (val.match(/:/g) || []).length
    if (colons > 1) return 'IPv6 地址需要用方括号包裹，例如 [::1]:1080'
    if (colons === 0) return '转发目标需为 host:port 形式'
    const i = val.indexOf(':')
    host = val.slice(0, i)
    portStr = val.slice(i + 1)
  }
  if (!/^\d+$/.test(portStr) || Number(portStr) < 1 || Number(portStr) > 65535) return '目标端口非法（1-65535）'
  if (!host) return '目标地址不能为空'
  if (!isIPLiteral(host) && !plausibleHostname(host)) return `目标地址非法：「${host}」不是合法 IP 或域名`
  return null
}

function isIPLiteral(host) {
  if (/^\d+\.\d+\.\d+\.\d+$/.test(host)) return host.split('.').every(p => Number(p) <= 255)
  // Bracketed IPv6 body: hex groups and colons (zone ids etc. stay invalid,
  // matching net.ParseIP).
  return host.includes(':') && /^[0-9a-fA-F:]+$/.test(host) && !host.includes(':::')
}

function plausibleHostname(s) {
  if (/^\d+\.\d+\.\d+\.\d+$/.test(s)) return false // IP-shaped but not a valid quad
  if (!/^[A-Za-z0-9._-]+$/.test(s)) return false
  const t = s.endsWith('.') ? s.slice(0, -1) : s
  if (!t) return false
  const last = t.split('.').pop()
  return !!last && !/^\d+$/.test(last)
}

/* Map a rule into the form's editable fields. The rule-list row carries split
   exit_host/exit_port; the detail view a combined exit string — accept either.
   exit_kind comes from the (possibly client-enriched) rule so edit prefills the
   right exit mode. */
export function ruleToForm(rule) {
  const exit = rule.exit != null ? rule.exit
    : (rule.exit_host && rule.exit_port ? `${rule.exit_host}:${rule.exit_port}` : '')
  return {
    node_id: rule.node_id,
    owner_id: rule.owner_id?.Valid ? rule.owner_id.Int64 : (rule.owner_id || 0),
    name: rule.name,
    proto: rule.proto,
    exit,
    exit_kind: rule.exit_kind === 'landing' ? 'landing' : 'custom',
    entry_port: rule.entry_listen_port > 0 ? String(rule.entry_listen_port) : '',
    comment: rule.comment || '',
    // 模式字段的语义是出口段（尾跳）；entry_mode 兜底兼容旧列表载荷，
    // 单点规则两者本就相同。
    mode: rule.exit_mode || rule.entry_mode || 'kernel',
    via_node_ids: rule.via_node_ids || [],
  }
}

/* Prefill for "copy": same chain/target, name suffixed _Copy. entry_port stays
   blank — the source rule still holds its port, so the copy needs a fresh one. */
export function copyInitial(rule) {
  return { ...ruleToForm(rule), name: `${rule.name}_Copy`, entry_port: '' }
}

/* Map the form's fields to the create/edit request body — the single source
   of the payload shape for every rules page, so a new field can't silently
   go missing from one of the call sites. form.mode is the exit-segment mode;
   it is sent as both exit_mode (the real field) and mode (legacy alias for
   single-node rules, so older servers keep honoring it). via_node_ids is
   always sent (never omitted): the form owns the whole chain, so an empty
   array means "clear the chain", not "leave it untouched". entry_family is not
   sent: the server derives it from the entry node's relay addresses. */
export function ruleFormToPayload(form) {
  return {
    node_id: Number(form.node_id), name: form.name, proto: form.proto,
    mode: form.mode || undefined, exit_mode: form.mode || undefined,
    exit: form.exit, entry_port: form.entry_port ? Number(form.entry_port) : undefined,
    comment: form.comment || undefined,
    via_node_ids: (form.via_node_ids || []).map(Number),
    owner_id: form.owner_id ? Number(form.owner_id) : undefined,
  }
}
