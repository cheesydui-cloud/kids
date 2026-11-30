import { useState, useEffect, useMemo } from 'react'
import { useParams, Link, useNavigate } from 'react-router-dom'
import { api } from '../../lib/api'
import { fmtBytes, fmtTrafficGB, pct, fmtDate, fmtTime, expiryBadge, nullStr, expiryRemainLabel, resetCycleLabel, toLocalDateTimeValue } from '../../lib/fmt'
import { Layout, useToast, useBlur, useCopyFmt } from '../../components/Layout'
import { Loading, Empty, Badge, Modal, useConfirm, ProbeChainButton, SensText } from '../../components/ui'
import { IdentityBar, DetailTabs, StatTile, SectionCard, TableBox } from '../../components/page'
import { copyToClipboard } from '../../lib/clipboard'
import { useRuleSpeed, fmtSpeed } from '../../lib/useSpeed'
import { fetchNodeRoles, nodeHasRole, ROLE_LANDING } from '../../lib/landing'
import { formatRuleCopyText } from '../../lib/relayCopy'
import { createLimiter } from '../../lib/limiter'
import { RuleFormModal, ruleToForm, ruleFormToPayload } from '../../components/RuleFormModal'
import UserConfigCard from './UserConfigCard'
import GrantedNodesCard from './GrantedNodesCard'
import LandingSourceCard from './LandingSourceCard'
import { UserCardModal } from '../../components/UserCardModal'
import { buildUserCardText, loadPanelBranding } from '../../lib/userCard'
import { QRCodeButton } from '../../components/QRCodeModal'
import { HealthDot } from '../../components/HealthDot'

// Cap concurrent probe-chain calls for 「测试全部」 (each request fans out hops).
const detailProbeLimit = createLimiter(6)

export default function UserDetail() {
  const { id } = useParams()
  const navigate = useNavigate()
  const toast = useToast()
  const blurred = useBlur()
  const { copyFmt } = useCopyFmt()
  const ruleSpeeds = useRuleSpeed()
  const [data, setData] = useState(null)
  const [loading, setLoading] = useState(true)
  const [allUsers, setAllUsers] = useState([])
  const [tab, setTab] = useState('overview')
  const [newPassword, setNewPassword] = useState(null)
  const [createOpen, setCreateOpen] = useState(false)
  const [editRule, setEditRule] = useState(null)
  const [bindings, setBindings] = useState([])
  const [nodeRoles, setNodeRoles] = useState({})
  const [probeAllTrigger, setProbeAllTrigger] = useState(0)
  const [loadError, setLoadError] = useState('')
  const [showCard, setShowCard] = useState(false)
  const [moreOpen, setMoreOpen] = useState(false)
  const [folders, setFolders] = useState([])
  const confirm = useConfirm()

  const load = (silent) => {
    if (!silent) { setLoading(true); setLoadError('') }
    api.get(`/users/${id}`).then(setData).catch((e) => setLoadError(e?.message || '加载失败')).finally(() => setLoading(false))
  }
  const refreshLandingForRules = () => {
    load(true)
    fetchNodeRoles().then(setNodeRoles).catch(() => setNodeRoles({}))
  }
  useEffect(() => { load() }, [id])
  useEffect(() => { api.get('/users').then(d => setAllUsers(d?.users || [])) }, [])
  useEffect(() => { api.get('/user-folders').then(d => setFolders(d?.folders || [])).catch(() => {}) }, [])
  useEffect(() => { api.get('/node-bindings').then(d => setBindings(d?.bindings || [])).catch(console.error) }, [])
  useEffect(() => { fetchNodeRoles().then(setNodeRoles).catch(() => setNodeRoles({})) }, [])
  useEffect(() => { setTab('overview'); setCreateOpen(false); setEditRule(null); setProbeAllTrigger(0) }, [id])

  // Acting as this user: only their granted relay nodes and landing-marked exits.
  const rawLanding = data?.landing_nodes || []
  const ruleFormLandingNodes = useMemo(
    () => rawLanding.filter(n => nodeHasRole(nodeRoles, n, ROLE_LANDING)),
    [rawLanding, nodeRoles],
  )

  if (loading) return <Layout><Loading /></Layout>
  if (!data) {
    return (
      <Layout>
        <Empty title={loadError ? '加载失败' : '用户不存在'} desc={loadError}>
          <button onClick={() => load()} className="btn-secondary text-xs mt-3">重试</button>
        </Empty>
      </Layout>
    )
  }

  const { user, nodes = [], grants = [], all_nodes = [], rules = [], landing_nodes = [] } = data
  const nodeMap = Object.fromEntries(all_nodes.map(n => [n.id, n]))
  const isRegularUser = user.role === 'user'
  const expiresAt = user.expires_at && user.expires_at > 0 ? user.expires_at : null
  const rate = user.billing_rate ?? 1
  const realUsed = user.traffic_used_bytes || 0
  const billableUsed = realUsed * rate
  const quota = user.traffic_quota_bytes || 0
  const billablePct = quota > 0 ? Number(pct(billableUsed, quota)) : 0
  const exp = expiresAt ? expiryBadge(expiresAt) : null
  // Live total of this user's rules (admin-only overview signal).
  const liveUp = rules.reduce((s, r) => s + ((ruleSpeeds[r.id] || {}).up || 0), 0)
  const liveDown = rules.reduce((s, r) => s + ((ruleSpeeds[r.id] || {}).down || 0), 0)
  const liveActive = rules.filter(r => {
    const sp = ruleSpeeds[r.id] || {}
    return (sp.up || 0) + (sp.down || 0) > 0
  }).length

  const toggleUser = async () => {
    if (!user.disabled) {
      if (!(await confirm({ title: '禁用用户', message: `禁用「${user.username}」？已下发的转发会停掉。`, confirmText: '禁用', danger: true }))) return
    }
    try { await api.post(`/users/${id}/toggle`); toast(user.disabled ? '已启用' : '已禁用'); load() } catch (err) { toast(err.message, 'error') }
  }
  const setGroup = async (groupId) => {
    try {
      await api.post(`/users/${id}/group`, { group_id: Number(groupId) || 0 })
      toast('分组已更新')
      load()
    } catch (err) { toast(err.message, 'error') }
  }
  const extendRenew = async (req) => {
    const base = expiresAt && expiresAt * 1000 > Date.now() ? new Date(expiresAt * 1000) : new Date()
    base.setDate(base.getDate() + 30)
    try {
      await api.post(`/users/${id}/expiry`, { expires_at: toLocalDateTimeValue(base) })
      await api.post(`/users/${id}/requests/${req.id}/done`)
      toast('已续期 30 天')
      load()
    } catch (err) { toast(err.message, 'error') }
  }
  const resetTraffic = async () => {
    if (!(await confirm({ title: '重置流量', message: `清零用户「${user.username}」的已用流量？`, confirmText: '重置', danger: true }))) return
    try { await api.post(`/users/${id}/reset-traffic`); toast('已重置'); load() } catch (err) { toast(err.message, 'error') }
  }
  const deleteUser = async () => {
    if (!(await confirm({ title: '删除用户', message: `删除用户「${user.username}」？关联的转发将被一并清除。`, confirmText: '删除', danger: true }))) return
    try { await api.del(`/users/${id}`); toast('已删除'); navigate('/users') } catch (err) { toast(err.message, 'error') }
  }
  const closeRequest = async (req) => {
    try {
      await api.post(`/users/${id}/requests/${req.id}/done`)
      toast('已标记处理')
      load()
    } catch (err) { toast(err.message, 'error') }
  }
  const resetPassword = async () => {
    if (!(await confirm({ title: '重置密码', message: `重置用户「${user.username}」的密码？新密码只显示一次，请及时复制保存。`, confirmText: '重置', danger: true }))) return
    try {
      const d = await api.post(`/users/${id}/reset-password`)
      if (d?.new_password) setNewPassword(d.new_password)
      return d
    } catch (err) { toast(err.message, 'error') }
  }

  const disableText = !user.disabled ? '' : (() => {
    const reason = nullStr(user.disable_reason)
    if (reason === '流量超额') return '流量超额'
    if (reason === '管理员手动禁用') return '手动禁用'
    return reason || '已禁用'
  })()
  const statusBadge = user.disabled
    ? <Badge color="amber">{disableText}</Badge>
    : <Badge color="green">正常</Badge>

  // Asia/Shanghai calendar day raw traffic (0:00–23:59); billable = raw × rate.
  const cycleUp = Math.round((user.traffic_up_bytes || 0) * (rate > 0 ? rate : 1))
  const cycleDown = Math.round((user.traffic_down_bytes || 0) * (rate > 0 ? rate : 1))
  const lifeUp = Math.round((user.total_traffic_up_bytes || 0) * (rate > 0 ? rate : 1))
  const lifeDown = Math.round((user.total_traffic_down_bytes || 0) * (rate > 0 ? rate : 1))
  const todayRaw = data?.today_raw_bytes || 0
  const todayBillable = todayRaw * rate
  const todayDay = data?.today_day || ''
  const yesterdayRaw = data?.yesterday_raw_bytes || 0
  const yesterdayBillable = yesterdayRaw * rate
  const yesterdayDay = data?.yesterday_day || ''
  const requests = Array.isArray(data?.requests) ? data.requests : []

  const chips = isRegularUser ? [
    {
      label: '流量',
      value: fmtTrafficGB(billableUsed, quota),
      tone: quota > 0 && billablePct >= 100 ? 'tone-danger' : quota > 0 && billablePct >= 90 ? 'tone-warn' : 'tone-blue',
      title: rate !== 1 ? `累计流量 ×${rate}` : '累计流量',
    },
    {
      label: '规则',
      value: `${rules.length}${user.max_forwards > 0 ? ` / ${user.max_forwards}` : ''}`,
      tone: 'tone-violet',
    },
    {
      label: '节点',
      value: `${nodes.length}`,
      tone: 'tone-teal',
    },
    {
      label: '落地',
      value: `${landing_nodes.length}`,
      tone: 'tone-blue',
    },
    {
      label: '到期',
      value: expiryRemainLabel(expiresAt),
      title: expiresAt ? fmtDate(expiresAt) : '永不过期',
      tone: exp?.color === 'red' ? 'tone-danger' : 'tone-ok',
    },
  ].filter(Boolean) : []
  if (isRegularUser) {
    const nowSec = Math.floor(Date.now() / 1000)
    let landingExp = 0
    for (const n of landing_nodes) {
      const t = n.expires_at || 0
      if (t > 0 && (landingExp === 0 || t < landingExp)) landingExp = t
    }
    const sooner = landingExp > 0 && (!expiresAt || landingExp < expiresAt) && landingExp <= nowSec + 7 * 86400
    if (sooner) {
      chips.push({
        label: '落地',
        value: landingExp <= nowSec ? '已到期' : '将到期',
        tone: landingExp <= nowSec ? 'tone-danger' : 'tone-warn',
        title: '有落地比账号更早到期',
      })
    }
  }

  const tabs = [{ id: 'overview', label: '概览' }]
  if (isRegularUser) {
    tabs.push(
      { id: 'config', label: '配置' },
      { id: 'grants', label: '授权线路', count: nodes.length },
      { id: 'landing', label: '落地节点', count: landing_nodes.length },
    )
  }
  tabs.push({ id: 'rules', label: '规则', count: rules.length })

  // If role changes mid-session, fall back to overview rather than rendering empty.
  const activeTab = tabs.some(t => t.id === tab) ? tab : 'overview'
  const avatar = (user.username || '?').slice(0, 2).toUpperCase()

  return (
    <Layout>
      <IdentityBar
        backTo="/users"
        backLabel="返回用户列表"
        avatar={avatar}
        title={user.username}
        badge={statusBadge}
        meta={`ID ${user.id} · ${user.role}`}
        extra={isRegularUser ? (
          <div className="mt-2 flex flex-wrap items-center gap-2 text-[12px]">
            <label className="text-ink-mut">分组</label>
            <select
              className="input-field !h-8 text-xs w-auto max-w-[180px]"
              value={String(user.group_id || 0)}
              onChange={e => setGroup(e.target.value)}
            >
              <option value="0">未分组</option>
              {folders.map(f => <option key={f.id} value={String(f.id)}>{f.name}</option>)}
            </select>
            <span className="text-ink-soft">{resetCycleLabel(user)}</span>
            <Badge color={user.unidirectional ? 'amber' : 'green'}>{user.unidirectional ? '单向计费' : '双向计费'}</Badge>
          </div>
        ) : null}
        chips={chips}
        actions={isRegularUser ? (
          <>
            <button onClick={() => setShowCard(true)} className="btn-primary text-xs">复制名片</button>
            <button onClick={toggleUser} className="btn-secondary text-xs">{user.disabled ? '启用' : '禁用'}</button>
            <button onClick={resetPassword} className="btn-secondary text-xs">重置密码</button>
            <div className="relative">
              <button type="button" onClick={() => setMoreOpen(v => !v)} className="btn-secondary text-xs">更多</button>
              {moreOpen && (
                <div className="absolute right-0 top-full z-20 mt-1 min-w-[140px] rounded-xl border border-line bg-surface shadow-lg p-1">
                  <button type="button" onClick={() => { setMoreOpen(false); resetTraffic() }} className="block w-full text-left px-3 py-2 text-xs rounded-lg hover:bg-raised">重置流量</button>
                  <button type="button" onClick={() => { setMoreOpen(false); deleteUser() }} className="block w-full text-left px-3 py-2 text-xs rounded-lg text-red-600 hover:bg-raised">删除</button>
                </div>
              )}
            </div>
          </>
        ) : null}
      />

      {isRegularUser && (
        <div className="mb-4">
          <div className="grid grid-cols-2 lg:grid-cols-4 gap-3">
            {[
              ['本期上行', cycleUp, '本周期出站，随重置清零'],
              ['本期下行', cycleDown, '本周期入站，随重置清零'],
              ['累计上行', lifeUp, '升级后的出站累计，管理员重置才清零'],
              ['累计下行', lifeDown, '升级后的入站累计，管理员重置才清零'],
            ].map(([label, bytes, hint]) => (
              <div key={label} className="rounded-2xl border border-line-soft bg-surface/80 px-4 py-3" title={hint}>
                <div className="text-[12px] font-bold text-ink tracking-wide mb-2">{label}</div>
                <div className="text-[18px] font-bold tabular-nums text-ink leading-tight">{fmtBytes(bytes)}</div>
              </div>
            ))}
          </div>
          <p className="mt-2 mb-0 text-[11px] text-ink-mut leading-relaxed">上行、下行从本次升级之后开始累计，不含升级前的已用。配额按{user.unidirectional ? '单向（仅出站）' : '双向（出站+入站）'}计算。最后一跳节点若是单向，这一跳只计出站。</p>
        </div>
      )}

      {isRegularUser && (
        <div className="mb-4 grid grid-cols-1 sm:grid-cols-2 gap-3">
          <div className="rounded-2xl border border-line-soft bg-surface/80 px-4 py-3">
            <div className="flex items-baseline justify-between gap-2 mb-2">
              <span className="text-[12px] font-bold text-ink tracking-wide">今日</span>
              <span className="text-[11px] text-ink-mut tabular-nums">{todayDay || '北京时间'} · 0:00–23:59</span>
            </div>
            <div className="text-[18px] font-bold tabular-nums text-ink leading-tight">{fmtBytes(todayBillable)}</div>
            {rate !== 1 && <p className="mt-1 mb-0 text-[11px] text-ink-mut">已按 ×{rate} 计入</p>}
          </div>
          <div className="rounded-2xl border border-line-soft bg-surface/80 px-4 py-3">
            <div className="flex items-baseline justify-between gap-2 mb-2">
              <span className="text-[12px] font-bold text-ink tracking-wide">昨日</span>
              <span className="text-[11px] text-ink-mut tabular-nums">{yesterdayDay || '上一自然日'}</span>
            </div>
            <div className="text-[18px] font-bold tabular-nums text-ink leading-tight">{fmtBytes(yesterdayBillable)}</div>
            {rate !== 1 && <p className="mt-1 mb-0 text-[11px] text-ink-mut">已按 ×{rate} 计入</p>}
          </div>
        </div>
      )}

      {requests.length > 0 && (
        <div className="card mb-4">
          <div className="card-header justify-between">
            <h3 className="text-[15px] font-bold">用户申请</h3>
            <span className="text-[12.5px] text-ink-mut">{requests.filter(r => r.status === 'open').length} 条待处理</span>
          </div>
          <div className="divide-y divide-line-soft">
            {requests.map(req => (
              <div key={req.id} className="flex items-start justify-between gap-3 px-5 py-3">
                <div className="min-w-0">
                  <div className="flex items-center gap-2 flex-wrap">
                    <Badge color={req.kind === 'quota' ? 'blue' : 'amber'}>{req.kind === 'quota' ? '加量' : '续期'}</Badge>
                    <Badge color={req.status === 'open' ? 'amber' : 'green'}>{req.status === 'open' ? '待处理' : '已处理'}</Badge>
                    <span className="text-[12px] text-ink-mut">{fmtTime(req.created_at)}</span>
                  </div>
                  {req.note && <p className="mt-1 text-[13px] text-ink-soft break-words">{req.note}</p>}
                </div>
                {req.status === 'open' && (
                  <div className="flex items-center gap-1.5 shrink-0">
                    {req.kind === 'renew' && (
                      <button type="button" className="btn-primary text-xs" onClick={() => extendRenew(req)}>+30 天</button>
                    )}
                    {req.kind === 'quota' && (
                      <button type="button" className="btn-primary text-xs" onClick={() => setTab('config')}>去改配额</button>
                    )}
                    <button type="button" className="btn-secondary text-xs" onClick={() => closeRequest(req)}>标为已处理</button>
                  </div>
                )}
              </div>
            ))}
          </div>
        </div>
      )}

      <DetailTabs tabs={tabs} active={activeTab} onChange={setTab} />

      {activeTab === 'overview' && (
        <div className="space-y-4">
          {isRegularUser && (
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <StatTile
                label="实时网速"
                value={<span className="text-[18px] sm:text-[20px]"><span className="text-emerald-600">↑{fmtSpeed(liveUp)}</span> <span className="text-emerald-600">↓{fmtSpeed(liveDown)}</span></span>}
                hint={`${liveActive} / ${rules.length} 条规则有流量`}
                tone="teal"
              />
            </div>
          )}

          {rules.length > 0 && (
            <SectionCard title="规则实时网速" subtitle={`共 ${rules.length} 条 · 仅管理员可见`}>
              <TableBox>
                <table className="tbl tbl-roomy">
                  <thead>
                    <tr>
                      <th className="w-[22%]">名称</th>
                      <th className="w-[20%]">节点</th>
                      <th className="w-[22%]">落地</th>
                      <th className="w-[20%]">实时</th>
                      <th className="w-[16%] text-right">{rate !== 1 ? `用量(×${rate})` : '用量'}</th>
                    </tr>
                  </thead>
                  <tbody>
                    {[...rules]
                      .sort((a, b) => {
                        const sa = ruleSpeeds[a.id] || {}
                        const sb = ruleSpeeds[b.id] || {}
                        return ((sb.up || 0) + (sb.down || 0)) - ((sa.up || 0) + (sa.down || 0))
                      })
                      .slice(0, 8)
                      .map(r => {
                        const sp = ruleSpeeds[r.id] || { up: 0, down: 0 }
                        return (
                          <tr key={r.id}>
                            <td className="font-semibold">
                              <Link to={`/rules/${r.id}`} className="link-accent hover:underline">{r.name}</Link>
                            </td>
                            <td className="font-mono text-[13px] text-ink-soft">{nodeMap[r.node_id]?.name || `#${r.node_id}`}</td>
                            <td className="text-[13px] text-ink-soft truncate max-w-[180px]" title={r.landing_name || ''}>{r.landing_name || '—'}</td>
                            <td className="font-mono text-[13px]">
                              <span className="text-emerald-600">↑{fmtSpeed(sp.up)}</span>
                              <span className="inline-block w-3" />
                              <span className="text-emerald-600">↓{fmtSpeed(sp.down)}</span>
                            </td>
                            <td className="text-right font-mono text-[13px]">{fmtBytes(Math.round((r.exit_bytes || 0) * rate))}</td>
                          </tr>
                        )
                      })}
                  </tbody>
                </table>
              </TableBox>
              {rules.length > 8 && (
                <div className="mt-2 text-right">
                  <button type="button" className="text-xs link-accent hover:underline" onClick={() => setTab('rules')}>
                    查看全部 {rules.length} 条规则
                  </button>
                </div>
              )}
            </SectionCard>
          )}
        </div>
      )}

      {activeTab === 'config' && isRegularUser && (
        <div className="detail-panel">
          <div className="detail-panel-header">
            <div>
              <h3 className="detail-panel-title">可编辑配置</h3>
              <div className="detail-panel-sub">到期、配额与备注</div>
            </div>
          </div>
          <div className="detail-panel-body">
            <UserConfigCard
              userId={id}
              expiresAt={expiresAt}
              maxForwards={user.max_forwards}
              quotaBytes={user.traffic_quota_bytes}
              resetDays={user.traffic_reset_days}
              adminNote={user.admin_note || ''}
              billingRate={user.billing_rate}
              unidirectional={!!user.unidirectional}
              onDone={load}
            />
          </div>
        </div>
      )}

      {activeTab === 'grants' && isRegularUser && (
        <GrantedNodesCard
          userId={id}
          nodes={nodes}
          grants={grants}
          allNodes={all_nodes}
          allUsers={allUsers}
          onDone={load}
          embedded
        />
      )}

      {activeTab === 'landing' && isRegularUser && (
        <LandingSourceCard
          userId={id}
          subURL={user.landing_sub_url}
          uris={user.landing_uris}
          nodes={landing_nodes}
          billingRate={rate}
          blurred={blurred}
          embedded
          onChanged={refreshLandingForRules}
        />
      )}

      {activeTab === 'rules' && (
        <SectionCard
          title="该用户的规则"
          subtitle={`${rules.length} 条`}
          actions={
            <div className="flex items-center gap-2">
              {rules.length > 0 && (
                <button
                  type="button"
                  className="btn-secondary text-xs"
                  onClick={() => setProbeAllTrigger(t => t + 1)}
                >
                  测试全部
                </button>
              )}
              <button type="button" className="btn-primary text-xs" onClick={() => setCreateOpen(true)}>
                ＋ 替用户创建规则
              </button>
            </div>
          }
        >
          {rules.length ? (
            <TableBox>
              <table className="tbl">
                <thead>
                  <tr>
                    <th>ID</th><th>名称</th><th>节点</th><th>落地 IP</th><th>网速</th>
                    <th className="text-right">{rate !== 1 ? `用量(×${rate})` : '用量'}</th>
                    <th className="text-right">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {rules.map(r => {
                    // Per-rule only — never fall back to node totals. Multiple rules
                    // on the same relay/composite share a node_id; node speed would
                    // make every row show the same rate when one of them is busy.
                    const sp = ruleSpeeds[r.id] || { up: 0, down: 0 }
                    const expiryMap = new Map()
                    for (const n of landing_nodes) {
                      if (n.expires_at > 0) expiryMap.set(`${n.host}:${n.port}`, n.expires_at)
                    }
                    const ruleCopyText = formatRuleCopyText(r, {
                      username: user.username,
                      expiryMap,
                      asYaml: copyFmt === 'yaml',
                    })
                    // QR always uses raw URI (not YAML) for client scanners.
                    const ruleQRText = formatRuleCopyText(r, {
                      username: user.username,
                      expiryMap,
                      asYaml: false,
                    })
                    const copyRuleLink = async () => {
                      if (!ruleCopyText) { toast('该规则没有可复制的链接', 'error'); return }
                      try {
                        await copyToClipboard(ruleCopyText)
                        toast('规则链接已复制')
                      } catch {
                        toast('复制失败', 'error')
                      }
                    }
                    const deleteRule = async () => {
                      if (!(await confirm({ title: '删除规则', message: `确认删除规则「${r.name}」？`, confirmText: '删除', danger: true }))) return
                      try {
                        await api.del(`/rules/${r.id}`)
                        toast('已删除')
                        load()
                      } catch (err) {
                        toast(err.message, 'error')
                      }
                    }
                    const node = nodeMap[r.node_id]
                    // Landing exit host:port — what the rule dials out to (not entry).
                    const landingIP = (r.exit_host && r.exit_port)
                      ? `${r.exit_host}:${r.exit_port}`
                      : (r.exit || '')
                    const landingLabel = r.landing_name || ''
                    return (
                      <tr key={r.id}>
                        <td className="font-mono text-xs text-ink-mut">{r.id}</td>
                        <td className="font-semibold">
                          <Link to={`/rules/${r.id}`} className="link-accent hover:underline">{r.name}</Link>
                        </td>
                        <td className="font-mono text-ink-soft">
                          <span className="inline-flex items-center gap-2">
                            <HealthDot online={node?.online} disabled={!!node?.disabled} showLabel={false} />
                            {node?.name || `#${r.node_id}`}
                          </span>
                        </td>
                        <td className="text-xs max-w-[220px]">
                          {landingIP ? (
                            <div className="min-w-0">
                              {landingLabel && (
                                <div className="text-ink font-medium truncate" title={landingLabel}>{landingLabel}</div>
                              )}
                              <div className="font-mono text-ink-soft truncate" title={landingIP}>
                                <SensText blurred={blurred}>{landingIP}</SensText>
                              </div>
                            </div>
                          ) : (
                            <span className="text-ink-mut">—</span>
                          )}
                        </td>
                        <td className="font-mono text-xs whitespace-nowrap">
                          <span className="inline-flex items-center gap-1.5">
                            <span className="text-emerald-600">↑{fmtSpeed(sp.up)}</span>
                            <span className="text-emerald-600">↓{fmtSpeed(sp.down)}</span>
                          </span>
                        </td>
                        <td className="text-right font-mono text-xs">{fmtBytes(Math.round((r.exit_bytes || 0) * rate))}</td>
                        <td className="text-right">
                          <div className="inline-flex items-center gap-2.5 flex-wrap justify-end">
                            <ProbeChainButton
                              ruleId={r.id}
                              probeAllTrigger={probeAllTrigger}
                              limit={detailProbeLimit}
                            />
                            <QRCodeButton text={ruleQRText} toast={toast} />
                            <button onClick={copyRuleLink} className="link-accent text-xs hover:underline">复制</button>
                            <button onClick={() => setEditRule(r)} className="link-accent text-xs hover:underline">编辑</button>
                            <button onClick={deleteRule} className="link-danger text-xs">删除</button>
                          </div>
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
            </TableBox>
          ) : <Empty title="该用户尚无规则" desc="可点击右上角「替用户创建规则」。" />}
        </SectionCard>
      )}

      <RuleFormModal
        open={createOpen}
        onClose={() => setCreateOpen(false)}
        title={`替 ${user.username} 创建规则`}
        submitLabel="创建规则"
        nodes={nodes}
        // Only this user's landing-marked exits (same scope as the user panel).
        landingNodes={ruleFormLandingNodes.length ? ruleFormLandingNodes : undefined}
        bindings={bindings}
        initial={{ owner_id: Number(id) }}
        onSubmit={async (form) => {
          const payload = ruleFormToPayload({ ...form, owner_id: Number(id) })
          await api.post('/rules', payload)
          toast('规则已创建')
          setCreateOpen(false)
          load()
        }}
      />

      <RuleFormModal
        open={!!editRule}
        onClose={() => setEditRule(null)}
        title="编辑规则"
        submitLabel="保存并重下发"
        nodes={nodes}
        landingNodes={ruleFormLandingNodes.length ? ruleFormLandingNodes : undefined}
        bindings={bindings}
        initial={editRule ? { ...ruleToForm(editRule), owner_id: Number(id) } : null}
        onSubmit={async (form) => {
          const payload = ruleFormToPayload({ ...form, owner_id: Number(id) })
          await api.put(`/rules/${editRule.id}`, payload)
          toast('已保存并重下发')
          setEditRule(null)
          load()
        }}
      />

      <Modal open={!!newPassword} onClose={() => setNewPassword(null)} title="新密码">
        <p className="text-sm text-ink-soft mb-3">新密码只显示这一次，请复制并妥善保存。关闭后将无法再次查看。</p>
        <div className="flex items-center gap-2">
          <code className="flex-1 font-mono text-sm bg-raised border border-line rounded-lg px-3 py-2.5 break-all select-all">{newPassword}</code>
          <button onClick={() => copyToClipboard(newPassword).then(() => toast('已复制')).catch(() => toast('复制失败', 'error'))} className="btn-primary flex-none px-4">复制</button>
        </div>
        <div className="flex justify-end gap-2 mt-5">
          <button onClick={async () => {
            try {
              const brand = await loadPanelBranding(api)
              const text = buildUserCardText({
                panelName: brand.panelName,
                panelURL: brand.panelURL,
                user,
                password: newPassword,
              })
              await copyToClipboard(text)
              toast('名片已复制')
            } catch { toast('复制失败', 'error') }
          }} className="btn-primary">复制含新密码的名片</button>
          <button onClick={() => setNewPassword(null)} className="btn-secondary">关闭</button>
        </div>
      </Modal>

      <UserCardModal
        open={showCard}
        onClose={() => setShowCard(false)}
        user={user}
        rules={rules}
        toast={toast}
      />
    </Layout>
  )
}
