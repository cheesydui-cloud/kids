import { useState, useEffect, useMemo } from 'react'
import { Link } from 'react-router-dom'
import { api } from '../lib/api'
import { fmtBytes, fmtTime, fmtDate, nullStr, nullInt, expiryBadge } from '../lib/fmt'
import { controlRemainLabel, isControlDown } from '../lib/nodeLink'
import { Layout } from '../components/Layout'
import { Loading, Badge, ErrorState } from '../components/ui'
import { PageHeader, TableBox } from '../components/page'
import { HourlyTrafficChart } from '../components/HourlyTrafficChart'
import { useRuleSpeed, fmtSpeed, sumRuleSpeeds } from '../lib/useSpeed'

const DAY = 86400

// Invisible widest-ish sample so ↑696 B/s vs ↑12.34 MB/s never changes the tile width.
const SPEED_SLOT = '↑999.99 MB/s'

function LiveSpeed({ value }) {
  return (
    <div className="flex flex-col gap-1.5 text-[15px] leading-none tabular-nums">
      <SpeedLine arrow="↑" bps={value.up} />
      <SpeedLine arrow="↓" bps={value.down} />
    </div>
  )
}

function SpeedLine({ arrow, bps }) {
  return (
    <span className="speed-readout relative inline-block whitespace-nowrap text-emerald-600">
      <span className="invisible select-none" aria-hidden="true">{SPEED_SLOT}</span>
      <span className="absolute inset-0 z-[1]">{arrow}{fmtSpeed(bps)}</span>
      <span className="speed-band-clip" aria-hidden="true">
        <span className="speed-band" />
      </span>
    </span>
  )
}

export default function Dashboard() {
  const [data, setData] = useState(null)
  const [users, setUsers] = useState(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [nowSec, setNowSec] = useState(() => Math.floor(Date.now() / 1000))
  const ruleSpeeds = useRuleSpeed()
  const live = useMemo(() => sumRuleSpeeds(ruleSpeeds), [ruleSpeeds])

  const load = () => {
    setLoading(true)
    setError('')
    Promise.all([
      api.get('/dashboard'),
      api.get('/users').catch(() => null),
    ]).then(([dash, userList]) => {
      setData(dash)
      setUsers(userList?.users || null)
    }).catch(e => {
      setError(e.message || '加载失败')
      setData(null)
    }).finally(() => setLoading(false))
  }

  useEffect(() => { load() }, [])
  useEffect(() => {
    const t = setInterval(() => setNowSec(Math.floor(Date.now() / 1000)), 30000)
    return () => clearInterval(t)
  }, [])

  const visibleData = useMemo(() => {
    if (!data) return data
    return { ...data, nodes: (data.nodes || []).filter(n => n.node_type !== 'self') }
  }, [data])
  const tenantUsers = useMemo(
    () => (Array.isArray(users) ? users.filter(u => u.username !== 'admin') : users),
    [users],
  )
  const attention = useMemo(() => buildAttention(visibleData, tenantUsers, nowSec), [visibleData, tenantUsers, nowSec])
  const attentionGroups = useMemo(() => groupAttention(attention), [attention])
  const expiryCalendar = useMemo(
    () => buildExpiryCalendar(tenantUsers, data?.landing_expiring || []),
    [tenantUsers, data?.landing_expiring],
  )

  if (loading) return <Layout><Loading /></Layout>
  if (error || !data) {
    return (
      <Layout>
        <ErrorState title="无法加载概览" desc={error || '请稍后重试。'} onRetry={load} />
      </Layout>
    )
  }

  const { total_bytes = 0, user_count = 0, today_raw_bytes = 0, month_raw_bytes = 0 } = data
  const visibleUsers = Array.isArray(users) ? users.filter(u => u.username !== 'admin') : null
  const visibleUserCount = visibleUsers ? visibleUsers.length : user_count

  const metrics = [
    { key: 'billed', label: '计费', value: fmtBytes(total_bytes), hint: '本期已计费' },
    { key: 'today', label: '今日', value: fmtBytes(today_raw_bytes || 0), hint: '实际最后一跳' },
    { key: 'month', label: '本月', value: fmtBytes(month_raw_bytes || 0), hint: '实际 · 每月 1 号清零' },
    { key: 'users', label: '用户', value: visibleUserCount, hint: '系统用户' },
    {
      key: 'live',
      label: '实时',
      value: <LiveSpeed value={live} />,
      hint: '全部规则入口',
    },
  ]

  return (
    <Layout>
      <PageHeader title="运营概览" />

      <div className="card mb-5">
        <div className="grid grid-cols-2 lg:grid-cols-[repeat(4,minmax(0,1fr))_minmax(10.5rem,1.15fr)]">
          {metrics.map((m, i) => (
            <div
              key={m.key}
              className={`px-5 py-4 min-w-0 border-line-soft ${i % 2 === 0 ? 'max-lg:border-r' : ''} ${i < 4 ? 'border-b lg:border-b-0' : ''} ${i < 4 ? 'lg:border-r' : ''}`}
            >
              <div className="text-[12px] font-medium text-ink-mut">{m.label}</div>
              <div className={`mt-1.5 font-bold leading-none tracking-tight tabular-nums ${m.key === 'live' ? '' : 'text-[22px]'} ${m.accent ? 'text-green-600 dark:text-green-400' : 'text-ink'}`}>
                {m.value}
              </div>
              <div className="mt-1.5 text-[12px] text-ink-mut truncate">{m.hint}</div>
            </div>
          ))}
        </div>
      </div>

      <HourlyTrafficChart series={data.hourly_raw || []} />

      {attentionGroups.length > 0 && (
        <div className="card mb-5">
          <div className="card-header justify-between">
            <h3 className="text-[15px] font-bold">需关注</h3>
            <span className="text-[12.5px] text-ink-mut">{attention.length} 项</span>
          </div>
          {attentionGroups.map(group => (
            <section key={group.id}>
              <div className="attention-group-head">
                <span>{group.label}</span>
                <span className="tabular-nums">{group.items.length}</span>
              </div>
              <div className="attention-list attention-scroll">
                {group.items.map(item => (
                  <Link key={item.key} to={item.to} className="attention-item">
                    <span className={`attention-dot ${item.tone}`} />
                    <div className="min-w-0 flex-1">
                      <div className="text-[13.5px] font-semibold text-ink truncate">{item.title}</div>
                      <div className="text-[12.5px] text-ink-mut mt-0.5 truncate">{item.desc}</div>
                    </div>
                    <Badge color={item.tone === 'danger' ? 'red' : item.tone === 'warn' ? 'amber' : 'blue'}>{item.tag}</Badge>
                  </Link>
                ))}
              </div>
            </section>
          ))}
        </div>
      )}

      {expiryCalendar.length > 0 && (
        <div className="card mb-5">
          <div className="card-header justify-between">
            <h3 className="text-[15px] font-bold">7 天内到期</h3>
            <span className="text-[12.5px] text-ink-mut">{expiryCalendar.length} 项</span>
          </div>
          <TableBox>
            <table className="tbl">
              <thead>
                <tr>
                  <th>类型</th>
                  <th>用户</th>
                  <th>名称</th>
                  <th>到期日</th>
                  <th>剩余</th>
                  <th className="text-right">状态</th>
                </tr>
              </thead>
              <tbody>
                {expiryCalendar.map(row => (
                  <tr key={row.key}>
                    <td>
                      <Badge color={row.kind === 'user' ? 'blue' : 'emerald'}>
                        {row.kind === 'user' ? '账号' : '落地'}
                      </Badge>
                    </td>
                    <td>
                      <Link to={`/users/${row.userId}`} className="font-semibold link-accent hover:underline">
                        {row.username}
                      </Link>
                    </td>
                    <td className="text-ink-soft text-[13px] truncate max-w-[220px]" title={row.name}>
                      {row.name}
                    </td>
                    <td className="font-mono text-xs">{fmtDate(row.expiresAt)}</td>
                    <td className="font-mono text-xs">
                      {row.daysLeft < 0
                        ? <span className="text-red-600">已过期</span>
                        : row.daysLeft === 0
                          ? <span className="text-amber-600">今天</span>
                          : `${row.daysLeft} 天`}
                    </td>
                    <td className="text-right">
                      {row.badge
                        ? <Badge color={row.badge.color}>{row.badge.label}</Badge>
                        : <span className="text-ink-mut text-xs">—</span>}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </TableBox>
        </div>
      )}
    </Layout>
  )
}

const ATTENTION_GROUPS = [
  { id: 'control', label: '管理断开' },
  { id: 'offline', label: '离线' },
  { id: 'error', label: '错误' },
  { id: 'expired', label: '已到期' },
  { id: 'quota', label: '流量用尽' },
  { id: 'disabled', label: '禁用' },
  { id: 'version', label: '版本落后' },
  { id: 'upgrade', label: '升级' },
  { id: 'soon', label: '即将到期' },
  { id: 'quota-high', label: '流量将尽' },
  { id: 'request', label: '用户申请' },
]

function groupAttention(items) {
  const by = new Map()
  for (const item of items) {
    if (!by.has(item.group)) by.set(item.group, [])
    by.get(item.group).push(item)
  }
  return ATTENTION_GROUPS.filter(g => by.has(g.id)).map(g => ({ ...g, items: by.get(g.id) }))
}

// Same rule as the node list: composite / self / disabled are skipped, a
// matching agent SHA is current, and the literal version "latest" is not lag.
function upgradeAttentionLabel(status) {
  if (status === 'error') return '升级失败'
  if (status === 'stuck') return '升级可能未生效'
  if (status === 'rolled_back') return '升级已回滚'
  return ''
}

function agentOutdated(n, latestVer, latestSHA) {
  if (!n || n.node_type === 'composite' || n.node_type === 'self' || n.disabled) return false
  if (n.agent_sha && latestSHA && n.agent_sha === latestSHA) return false
  if (n.agent_version === 'latest') return false
  return !!(n.agent_version && n.agent_version !== latestVer)
}

function buildAttention(data, users, nowSec) {
  if (!data) return []
  const items = []
  const now = nowSec || Math.floor(Date.now() / 1000)
  const nodes = data.nodes || []
  const latestVer = data.latest_agent_version || ''
  const latestSHA = data.latest_agent_sha || ''

  for (const n of nodes) {
    if (n.disabled) {
      items.push({
        key: `node-dis-${n.id}`,
        group: 'disabled',
        to: `/nodes/${n.id}`,
        tone: 'warn',
        tag: '禁用',
        title: n.name,
        desc: '节点已禁用',
      })
      continue
    }
    const lastErr = nullStr(n.last_error)
    if (n.node_type !== 'composite' && lastErr) {
      items.push({
        key: `node-err-${n.id}`,
        group: 'error',
        to: `/nodes/${n.id}`,
        tone: 'danger',
        tag: '错误',
        title: n.name,
        desc: lastErr.slice(0, 80),
      })
      continue
    }
    if (n.online !== 1) {
      const down = Array.isArray(n.down_hops) ? n.down_hops.filter(Boolean) : []
      if (isControlDown(n, data.panel_lease_hours, now)) {
        items.push({
          key: `node-ctl-${n.id}`,
          group: 'control',
          to: `/nodes/${n.id}`,
          tone: 'warn',
          tag: '管理断开',
          title: n.name,
          desc: controlRemainLabel(n, data.panel_lease_hours, now),
        })
      } else {
        items.push({
          key: `node-off-${n.id}`,
          group: 'offline',
          to: `/nodes/${n.id}`,
          tone: 'danger',
          tag: '离线',
          title: n.name,
          desc: down.length
            ? `跳 ${down.join('、')} 离线`
            : (n.last_seen ? `最后心跳 ${fmtTime(n.last_seen)}` : '暂无心跳'),
        })
      }
    }
  }
  for (const n of nodes) {
    if (!agentOutdated(n, latestVer, latestSHA)) continue
    items.push({
      key: `node-ver-${n.id}`,
      group: 'version',
      to: `/nodes/${n.id}`,
      tone: 'warn',
      tag: '版本落后',
      title: n.name,
      desc: `当前 ${n.agent_version}${latestVer ? `，面板 ${latestVer}` : ''}`,
    })
  }
  for (const n of nodes) {
    if (n.disabled) continue
    const exp = n.expires_at || 0
    if (exp > 0 && exp <= now) {
      items.push({
        key: `node-exp-${n.id}`,
        group: 'expired',
        to: `/nodes/${n.id}`,
        tone: 'danger',
        tag: '已过期',
        title: n.name,
        desc: '节点已过期',
      })
    } else if (exp > 0 && exp - now <= 7 * DAY) {
      const days = Math.max(1, Math.ceil((exp - now) / DAY))
      items.push({
        key: `node-soon-${n.id}`,
        group: 'soon',
        to: `/nodes/${n.id}`,
        tone: 'warn',
        tag: `${days} 天内到期`,
        title: n.name,
        desc: '节点即将到期',
      })
    }
    const up = upgradeAttentionLabel(n.upgrade_attention)
    if (up) {
      items.push({
        key: `node-up-${n.id}`,
        group: 'upgrade',
        to: `/nodes/${n.id}`,
        tone: 'warn',
        tag: up,
        title: n.name,
        desc: up,
      })
    }
  }

  if (Array.isArray(users)) {
    for (const u of users) {
      if (u.role === 'admin') continue
      const exp = nullInt(u.expires_at) || 0
      if (exp > 0) {
        if (exp <= now) {
          items.push({
            key: `user-exp-${u.id}`,
            group: 'expired',
            to: `/users/${u.id}`,
            tone: 'danger',
            tag: '已到期',
            title: u.username,
            desc: '账号已过期，请续期或禁用',
          })
        } else if (exp - now <= 7 * DAY) {
          const days = Math.max(1, Math.ceil((exp - now) / DAY))
          items.push({
            key: `user-soon-${u.id}`,
            group: 'soon',
            to: `/users/${u.id}`,
            tone: 'warn',
            tag: `${days} 天内到期`,
            title: u.username,
            desc: '账号即将到期',
          })
        }
      }
      const quota = u.traffic_quota_bytes || 0
      const used = u.cycle_billed || 0
      if (quota > 0) {
        const ratio = used / quota
        if (ratio >= 1) {
          items.push({
            key: `user-quota-${u.id}`,
            group: 'quota',
            to: `/users/${u.id}`,
            tone: 'danger',
            tag: '流量用尽',
            title: u.username,
            desc: `${fmtBytes(used)} / ${fmtBytes(quota)}`,
          })
        } else if (ratio >= 0.9) {
          items.push({
            key: `user-quota-high-${u.id}`,
            group: 'quota-high',
            to: `/users/${u.id}`,
            tone: 'warn',
            tag: '流量将尽',
            title: u.username,
            desc: `已用 ${Math.round(ratio * 100)}%`,
          })
        }
      }
      const kinds = Array.isArray(u.open_requests) ? u.open_requests : []
      if (kinds.includes('renew')) {
        items.push({
          key: `user-req-renew-${u.id}`,
          group: 'request',
          to: `/users/${u.id}`,
          tone: 'warn',
          tag: '待续期',
          title: u.username,
          desc: '用户提交了续期申请',
        })
      }
      if (kinds.includes('quota')) {
        items.push({
          key: `user-req-quota-${u.id}`,
          group: 'request',
          to: `/users/${u.id}`,
          tone: 'warn',
          tag: '待加量',
          title: u.username,
          desc: '用户提交了加量申请',
        })
      }
    }
  }

  return items
}

/** Merge account + landing exits due within 7 days. Hidden when empty. */
function buildExpiryCalendar(users, landingExpiring) {
  const now = Math.floor(Date.now() / 1000)
  const rows = []

  if (Array.isArray(users)) {
    for (const u of users) {
      if (u.role === 'admin' || u.disabled) continue
      const exp = nullInt(u.expires_at) || 0
      if (exp <= 0) continue
      if (exp > now + 7 * DAY) continue
      const daysLeft = Math.ceil((exp - now) / DAY)
      rows.push({
        key: `user-${u.id}`,
        kind: 'user',
        userId: u.id,
        username: u.username,
        name: '账号到期',
        expiresAt: exp,
        daysLeft,
        badge: expiryBadge(exp),
      })
    }
  }

  if (Array.isArray(landingExpiring)) {
    for (const e of landingExpiring) {
      const exp = e.expires_at || 0
      if (exp <= 0) continue
      const daysLeft = Math.ceil((exp - now) / DAY)
      const hostPort = e.port ? `${e.host}:${e.port}` : e.host
      rows.push({
        key: `land-${e.user_id}-${e.host}-${e.port}`,
        kind: 'landing',
        userId: e.user_id,
        username: e.username,
        name: e.name || hostPort || '落地',
        expiresAt: exp,
        daysLeft,
        badge: expiryBadge(exp),
      })
    }
  }

  rows.sort((a, b) => a.expiresAt - b.expiresAt)
  return rows.slice(0, 50)
}
