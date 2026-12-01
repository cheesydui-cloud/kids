const MB = 1048576
const GB = 1073741824

/** Format a byte count with an adaptive unit (B/KB/MB/GB/TB), one decimal. */
export function fmtBytes(n) {
  if (n == null || n === 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  let v = n
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return (i === 0 ? v : v.toFixed(1)) + ' ' + units[i]
}

function fmtAdaptive(bytes) {
  if (bytes < GB) return (bytes / MB).toFixed(1) + ' MB'
  return (bytes / GB).toFixed(1) + ' GB'
}

/** Format used/quota traffic; sub-1 GB values shown as MB. */
/** Legacy raw×rate helper. Quota screens read cycle_billed or cycle_raw from the server. */
export function billedUsedBytes(used, rate) {
  const n = Number(rate)
  return Math.round((used || 0) * (n > 0 ? n : 1))
}

export function fmtTrafficGB(used, quota) {
  const u = fmtAdaptive(used || 0)
  if (!quota || quota === 0) return `${u} / ∞`
  return `${u} / ${fmtAdaptive(quota)}`
}

/** Chinese label for a stable agent disconnect code. Unknown codes pass through. */
export function disconnectReasonLabel(code) {
  if (!code) return ''
  const labels = {
    watchdog_stale: '看门狗超时',
    dial_fail: '拨号失败',
    hello_rejected: '面板拒绝',
    hello_timeout: '握手超时',
    dial_or_hello_timeout: '握手超时',
    hello_write_fail: '握手发送失败',
    connection_drop: '连接中断',
    dial_drop: '拨号中断',
    panel_going_away: '面板重启',
    panel_close: '面板关闭',
    panel_policy: '面板拒绝策略',
    read_timeout: '读超时',
    short_session: '刚连上就断开',
    session_panic: '会话异常',
    session_error: '会话错误',
    pre_hello_fail: '握手前失败',
    agent_stop: '主动停止',
    context_canceled: '进程退出',
  }
  return labels[code] || code
}

export function fmtDuration(sec) {
  const n = Math.max(0, Math.floor(sec || 0))
  if (n < 60) return `${n} 秒`
  if (n < 3600) return `${Math.floor(n / 60)} 分钟`
  if (n < 86400) return `${Math.floor(n / 3600)} 小时`
  return `${Math.floor(n / 86400)} 天`
}

export function fmtTime(unix) {
  if (!unix) return '--'
  const diff = Math.floor(Date.now() / 1000) - unix
  if (diff < 0) return '刚刚'
  if (diff < 60) return `${diff} 秒前`
  if (diff < 3600) return `${Math.floor(diff / 60)} 分钟前`
  if (diff < 86400) return `${Math.floor(diff / 3600)} 小时前`
  return `${Math.floor(diff / 86400)} 天前`
}

export function fmtDate(unix) {
  if (!unix) return '--'
  const d = new Date(unix * 1000)
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  if (hh === '23' && mm === '59') return `${y}-${m}-${day}`
  return `${y}-${m}-${day} ${hh}:${mm}`
}

export function fmtDateInput(unix) {
  if (!unix) return ''
  const d = new Date(unix * 1000)
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  return `${y}-${m}-${day} ${hh}:${mm}`
}

export function parseLocalDateTime(s) {
  if (!s || typeof s !== 'string') return null
  const t = s.trim().replace('T', ' ').replace(/\//g, '-').replace(/\./g, '-')
  let m = /^(\d{4})-(\d{1,2})-(\d{1,2})(?:[ T](\d{1,2}):(\d{1,2})(?::(\d{1,2}))?)?$/.exec(t)
  if (!m) return null
  const y = Number(m[1]), mo = Number(m[2]), d = Number(m[3])
  const hh = m[4] != null ? Number(m[4]) : 23
  const mm = m[5] != null ? Number(m[5]) : 59
  const ss = m[6] != null ? Number(m[6]) : (m[4] != null ? 0 : 59)
  if (mo < 1 || mo > 12 || d < 1 || d > 31 || hh > 23 || mm > 59 || ss > 59) return null
  const dt = new Date(y, mo - 1, d, hh, mm, ss)
  if (dt.getFullYear() !== y || dt.getMonth() !== mo - 1 || dt.getDate() !== d) return null
  return dt
}

export function toLocalDateTimeValue(dt) {
  if (!dt) return ''
  const y = dt.getFullYear()
  const m = String(dt.getMonth() + 1).padStart(2, '0')
  const d = String(dt.getDate()).padStart(2, '0')
  const hh = String(dt.getHours()).padStart(2, '0')
  const mm = String(dt.getMinutes()).padStart(2, '0')
  return `${y}-${m}-${d} ${hh}:${mm}`
}

export function unixFromDateInput(s) {
  const dt = parseLocalDateTime(s)
  if (!dt) return 0
  return Math.floor(dt.getTime() / 1000)
}

export function pct(used, total) {
  if (!total || total === 0) return '0'
  return ((used / total) * 100).toFixed(1)
}

/** Extract Int64 from Go sql.NullInt64 JSON shape */
export function nullInt(v) {
  if (v == null) return null
  if (typeof v === 'object' && 'Valid' in v) return v.Valid ? v.Int64 : null
  return v
}

/** Extract String from Go sql.NullString JSON shape */
export function nullStr(v) {
  if (v == null) return null
  if (typeof v === 'object' && 'Valid' in v) return v.Valid ? v.String : null
  return v
}

export function isExpired(unix) {
  if (!unix) return false
  return unix < Math.floor(Date.now() / 1000)
}

/** Returns expiry status badge info. Window matches the dashboard (7 days).
 *  - >7 days: { color: 'green', label: '正常' }
 *  - ≤7 days & not expired: { color: 'red', label: '即将到期' }
 *  - expired: { color: 'red', label: '已过期' }
 *  - no expiry: null */
export function expiryBadge(unix) {
  if (!unix || unix <= 0) return null
  const now = Math.floor(Date.now() / 1000)
  if (unix <= now) return { color: 'red', label: '已过期' }
  const daysLeft = (unix - now) / 86400
  return daysLeft > 7 ? { color: 'green', label: '正常' } : { color: 'red', label: '即将到期' }
}

/** Account reset cycle label. Window is anchored to created_at, same as the server. */
export function resetCycleLabel(user) {
  if (user?.role === 'admin') return '管理员'
  const day = Number(user?.traffic_reset_day) || 0
  if (day >= 1 && day <= 28) return `每月 ${day} 日 0 点`
  if (day >= 29 && day <= 31) return '每月最后一天 0 点'
  const days = Number(user?.traffic_reset_days) || 0
  if (days <= 0) return '不重置'
  const created = Number(user?.created_at) || 0
  if (!created) return `每 ${days} 天`
  const now = Date.now() / 1000
  const period = days * 86400
  const elapsed = Math.max(0, now - created)
  const cycleStart = created + Math.floor(elapsed / period) * period
  const last = Number(user?.last_traffic_reset_at) || 0
  if (last < cycleStart) return `每 ${days} 天 · 待重置`
  return `每 ${days} 天 · 下次 ${fmtDate(cycleStart + period)}`
}

export function expiryRemainLabel(unix) {
  if (!unix) return '永不过期'
  const days = Math.ceil((unix - Date.now() / 1000) / 86400)
  if (days <= 0) return '已过期'
  return `还剩 ${days} 天`
}
