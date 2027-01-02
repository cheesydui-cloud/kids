import { useState, useEffect, useRef } from 'react'
import { api } from '../lib/api'
import { Layout, useToast, useUser } from '../components/Layout'
import { Loading, useConfirm } from '../components/ui'
import { PageHeader } from '../components/page'
import { BrandBadge } from '../components/BrandMark'
import { applySkin, normalizeSkin } from '../lib/theme'
import { fmtDate } from '../lib/fmt'
import { copyToClipboard } from '../lib/clipboard'

const SKINS = [
  {
    id: 'xuan',
    name: '宣纸',
    desc: '奶油纸底，默认',
    swatch: { app: '#f6f1ea', surface: '#fffdf9', line: '#cfc4b6', brand: '#9a4a28' },
  },
  {
    id: 'porcelain',
    name: '瓷白',
    desc: '石灰底 + 真白卡',
    swatch: { app: '#f4f1ec', surface: '#ffffff', line: '#ddd6cc', brand: '#9a4a28' },
  },
  {
    id: 'pixel',
    name: '点阵',
    desc: '硬边釉面，无模糊',
    swatch: { app: '#f3eee6', surface: '#fffaf3', line: '#c4b49f', brand: '#9a4a28' },
  },
  {
    id: 'hud',
    name: '航电',
    desc: '深空坐标网，整站锁定暗色',
    swatch: { app: '#070b12', surface: '#0d1520', line: '#3ef0ff', brand: '#3ef0ff' },
  },
]

const TABS = [
  { id: 'panel', label: '面板' },
  { id: 'po0', label: 'Po0' },
  { id: 'update', label: '更新' },
  { id: 'forward', label: '转发' },
  { id: 'autoswitch', label: '线路切换' },
  { id: 'cloudflare', label: 'Cloudflare' },
  { id: 'migrate', label: '迁移' },
]

let po0RowSeq = 1

function po0RowsFromEntries(entries) {
  return (entries || []).map(e => ({
    key: `saved-${po0RowSeq++}`,
    name: e.name || '',
    keepName: e.name || '',
    prefix: e.prefix || '',
    slot: e.slot,
    inModule: !!e.in_module,
    token: '',
  }))
}

function blankPo0Row() {
  return { key: `new-${po0RowSeq++}`, name: '', keepName: '', prefix: '', slot: undefined, inModule: true, token: '' }
}

function rowLooksPinned(row) {
  if (row.slot === 0 || row.slot) return true
  return /@[0-9]+\s*$/.test(row.token || '')
}

function DailyReportList({ reports }) {
  const [openID, setOpenID] = useState(null)
  if (!reports) return null
  const list = reports.reports || []
  if (!list.length) return <p className="text-[12px] text-ink-mut m-0">暂无日报记录。</p>
  return (
    <div className="border border-line rounded-lg divide-y divide-[color:var(--line)]">
      {list.slice(0, 7).map(r => (
        <div key={r.id} className="px-3 py-2">
          <button type="button" className="w-full flex items-center gap-2 text-left" onClick={() => setOpenID(openID === r.id ? null : r.id)}>
            <span className="text-[13px] font-semibold">{r.day}</span>
            {r.sent
              ? <span className="text-[11px] px-1.5 py-0.5 rounded bg-emerald-100 text-emerald-700">已发送 · {r.channel}</span>
              : <span className="text-[11px] px-1.5 py-0.5 rounded bg-amber-100 text-amber-700">未发送（无通道）</span>}
            <span className="text-[12px] text-ink-mut ml-auto">{openID === r.id ? '收起' : '展开'}</span>
          </button>
          {openID === r.id && <pre className="text-[12px] whitespace-pre-wrap mt-2 mb-1 text-ink-soft">{r.body}</pre>}
        </div>
      ))}
    </div>
  )
}

export default function Settings() {
  const [tab, setTab] = useState('panel')
  const [form, setForm] = useState({
    panel_url: '',
    panel_name: '',
    monitor_url: '',
    alert_webhook_url: '',
    alert_telegram_token: '',
    alert_telegram_configured: false,
    alert_telegram_prefix: '',
    alert_clear_telegram: false,
    alert_telegram_chat_id: '',
    unattr_alert_threshold_mb: 100,
    daily_report_time: '09:00',
    daily_report_enabled: true,
    panel_skin: 'xuan',
    logo_url: '',
    show_rate_to_user: false,
    traffic_ledger_only: false,
    pool_size: 4,
    panel_lease_hours: 24,
    cf_token_configured: false,
    cf_token_prefix: '',
    cf_api_token: '',
    cf_clear_token: false,
    cf_zone_name: '',
    cf_ttl: 1,
    po0_rows: [],
    po0_fw_configured: false,
    po0_clear_fw: false,
    asw_enabled: false,
    asw_user_topology_enabled: true,
    asw_seg_alert_enabled: true,
    asw_seg_alert_cycles: 3,
    asw_seg_alert_cooldown_s: 3600,
    asw_probe_interval_s: 30,
    asw_margin: 15,
    asw_confirm_cycles: 3,
    asw_min_dwell_s: 600,
    asw_cooldown_s: 600,
    asw_hard_cooldown_s: 120,
    asw_max_chains: 5,
    asw_rate_per_min: 5,
    asw_rate_per_hour: 30,
  })
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [logoBusy, setLogoBusy] = useState(false)
  const [reports, setReports] = useState(null)
  const [reportBusy, setReportBusy] = useState(false)
  const loadReports = () => api.get('/daily-reports').then(d => setReports(d)).catch(() => setReports(null))
  useEffect(() => { loadReports() }, [])
  const runReportNow = async () => {
    setReportBusy(true)
    try {
      const rep = await api.post('/daily-reports/run', {})
      toast(rep.sent ? '日报已发送' : '日报已生成（未配推送通道，仅存记录）')
      loadReports()
    } catch (e) {
      toast(e.message || '生成失败', 'error')
    } finally {
      setReportBusy(false)
    }
  }
  const [error, setError] = useState('')
  const fileRef = useRef(null)
  const toast = useToast()
  const confirm = useConfirm()
  const { applySession, setLogoUrl, version, panelSkin } = useUser()
  const [upd, setUpd] = useState(null)
  const [updBusy, setUpdBusy] = useState(false)
  const [updErr, setUpdErr] = useState('')
  const pollRef = useRef(null)
  const migrateFileRef = useRef(null)
  const [migrateBusy, setMigrateBusy] = useState(false)
  const [migrateConfirmText, setMigrateConfirmText] = useState('')
  const [migratePass, setMigratePass] = useState('')
  const [migrateImportPass, setMigrateImportPass] = useState('')

  useEffect(() => {
    api.get('/settings').then(data => {
      setForm(f => ({
        ...f,
        panel_url: data.panel_url || '',
        panel_name: data.panel_name || '',
        monitor_url: data.monitor_url || '',
        alert_webhook_url: data.alert_webhook_url || '',
        alert_telegram_token: '',
        alert_telegram_configured: !!data.alert_telegram_configured,
        alert_telegram_prefix: data.alert_telegram_prefix || '',
        alert_clear_telegram: false,
        alert_telegram_chat_id: data.alert_telegram_chat_id || '',
        unattr_alert_threshold_mb: data.unattr_alert_threshold_mb ?? 100,
        daily_report_time: data.daily_report_time || '09:00',
        daily_report_enabled: data.daily_report_enabled !== false,
        panel_skin: normalizeSkin(data.panel_skin),
        logo_url: data.logo_url || '',
        show_rate_to_user: !!data.show_rate_to_user,
        traffic_ledger_only: !!data.traffic_ledger_only,
        pool_size: data.pool_size ?? 4,
        panel_lease_hours: data.panel_lease_hours ?? 24,
        cf_token_configured: !!data.cf_token_configured,
        cf_token_prefix: data.cf_token_prefix || '',
        cf_api_token: '',
        cf_clear_token: false,
        cf_zone_name: data.cf_zone_name || '',
        cf_ttl: data.cf_ttl ?? 1,
        po0_rows: po0RowsFromEntries(data.po0_fw_entries),
        po0_fw_configured: !!data.po0_fw_configured,
        po0_clear_fw: false,
        ...(data.autoswitch ? {
          asw_enabled: !!data.autoswitch.enabled,
          asw_user_topology_enabled: data.autoswitch.user_topology_enabled !== false,
          asw_seg_alert_enabled: data.autoswitch.seg_alert_enabled !== false,
          asw_seg_alert_cycles: data.autoswitch.seg_alert_cycles ?? 3,
          asw_seg_alert_cooldown_s: data.autoswitch.seg_alert_cooldown_s ?? 3600,
          asw_probe_interval_s: data.autoswitch.probe_interval_s ?? 30,
          asw_margin: data.autoswitch.margin ?? 15,
          asw_confirm_cycles: data.autoswitch.confirm_cycles ?? 3,
          asw_min_dwell_s: data.autoswitch.min_dwell_s ?? 600,
          asw_cooldown_s: data.autoswitch.cooldown_s ?? 600,
          asw_hard_cooldown_s: data.autoswitch.hard_cooldown_s ?? 120,
          asw_max_chains: data.autoswitch.max_chains ?? 5,
          asw_rate_per_min: data.autoswitch.rate_per_min ?? 5,
          asw_rate_per_hour: data.autoswitch.rate_per_hour ?? 30,
        } : {}),
      }))
    }).catch(e => setError(e.message)).finally(() => setLoading(false))
  }, [])

  const set = (k, v) => setForm(f => ({ ...f, [k]: v }))

  const savedSkinRef = useRef(panelSkin)
  savedSkinRef.current = panelSkin
  useEffect(() => () => applySkin(savedSkinRef.current), [])

  const applyLogo = (url) => {
    const next = url ? `${url.split('?')[0]}?t=${Date.now()}` : ''
    set('logo_url', next)
    if (setLogoUrl) setLogoUrl(next)
    applySession({ logo_url: next })
  }

  const submit = async (e) => {
    if (e && e.preventDefault) e.preventDefault()
    setError('')
    const ps = parseInt(form.pool_size, 10)
    if (isNaN(ps) || ps < 0 || ps > 64) {
      setError('TCP 连接池数必须在 0-64 之间')
      return
    }
    const leaseH = parseInt(form.panel_lease_hours, 10)
    if (isNaN(leaseH) || leaseH < 1 || leaseH > 168) {
      setError('面板离线租约必须在 1–168 小时之间')
      return
    }
    const ttl = parseInt(form.cf_ttl, 10)
    if (isNaN(ttl) || ttl < 1) {
      setError('CF TTL 至少为 1（1 = Auto）')
      return
    }
    const aswNums = {}
    if (tab === 'autoswitch') {
      const fields = [
        ['asw_probe_interval_s', '探测周期', 15, 120],
        ['asw_margin', '切换裕度', 1, 100],
        ['asw_confirm_cycles', '确认周期', 1, 20],
        ['asw_min_dwell_s', '最小驻留', 0, 86400],
        ['asw_cooldown_s', '质量切换冷却', 0, 86400],
        ['asw_hard_cooldown_s', '硬切换冷却', 0, 3600],
        ['asw_max_chains', '每组候选上限', 2, 20],
        ['asw_rate_per_min', '每分钟全局切换上限', 1, 600],
        ['asw_rate_per_hour', '每小时全局切换上限', 1, 10000],
        ['asw_seg_alert_cycles', '段报警连续周期', 1, 20],
        ['asw_seg_alert_cooldown_s', '段报警冷却', 60, 86400],
      ]
      for (const [key, label, lo, hi] of fields) {
        const v = parseInt(form[key], 10)
        if (isNaN(v) || v < lo || v > hi) {
          setError(`${label}必须在 ${lo}-${hi} 之间`)
          return
        }
        aswNums[key] = v
      }
    }
    setSaving(true)
    try {
      const body = {
        panel_url: form.panel_url,
        panel_name: form.panel_name,
        monitor_url: form.monitor_url,
        alert_webhook_url: form.alert_webhook_url,
        alert_telegram_chat_id: form.alert_telegram_chat_id,
        unattr_alert_threshold_mb: Math.max(1, parseInt(form.unattr_alert_threshold_mb, 10) || 100),
        daily_report_time: form.daily_report_time || '09:00',
        daily_report_enabled: !!form.daily_report_enabled,
        alert_clear_telegram: !!form.alert_clear_telegram,
        panel_skin: form.panel_skin,
        show_rate_to_user: form.show_rate_to_user,
        traffic_ledger_only: !!form.traffic_ledger_only,
        pool_size: ps,
        panel_lease_hours: leaseH,
        cf_zone_name: form.cf_zone_name,
        cf_ttl: ttl,
        cf_clear_token: !!form.cf_clear_token,
        ...(tab === 'autoswitch' ? {
          autoswitch: {
            enabled: !!form.asw_enabled,
            user_topology_enabled: !!form.asw_user_topology_enabled,
            seg_alert_enabled: !!form.asw_seg_alert_enabled,
            seg_alert_cycles: aswNums.asw_seg_alert_cycles,
            seg_alert_cooldown_s: aswNums.asw_seg_alert_cooldown_s,
            probe_interval_s: aswNums.asw_probe_interval_s,
            margin: aswNums.asw_margin,
            confirm_cycles: aswNums.asw_confirm_cycles,
            min_dwell_s: aswNums.asw_min_dwell_s,
            cooldown_s: aswNums.asw_cooldown_s,
            hard_cooldown_s: aswNums.asw_hard_cooldown_s,
            max_chains: aswNums.asw_max_chains,
            rate_per_min: aswNums.asw_rate_per_min,
            rate_per_hour: aswNums.asw_rate_per_hour,
          },
        } : {}),
        po0_clear_fw: tab === 'po0' && !!form.po0_clear_fw,
        po0_fw_set: tab === 'po0' && !form.po0_clear_fw,
        po0_fw_items: tab !== 'po0' || form.po0_clear_fw ? [] : form.po0_rows
          .filter(r => r.name.trim() || r.token.trim() || r.keepName)
          .map(r => ({
            name: r.name.trim(),
            token: r.token.trim(),
            keep_name: r.token.trim() ? '' : r.keepName,
            in_module: !!r.inModule,
          })),
      }
      if (!form.cf_clear_token && form.cf_api_token.trim()) {
        body.cf_api_token = form.cf_api_token.trim()
      }
      if (!form.alert_clear_telegram && form.alert_telegram_token.trim()) {
        body.alert_telegram_token = form.alert_telegram_token.trim()
      }
      await api.post('/settings', body)
      toast('设置已保存')
      const data = await api.get('/settings')
      applySession({ panel_name: form.panel_name, monitor_url: data.monitor_url || '', panel_skin: data.panel_skin || 'xuan' })
      setForm(f => ({
        ...f,
        monitor_url: data.monitor_url || '',
        alert_webhook_url: data.alert_webhook_url || '',
        alert_telegram_token: '',
        alert_telegram_configured: !!data.alert_telegram_configured,
        alert_telegram_prefix: data.alert_telegram_prefix || '',
        alert_clear_telegram: false,
        alert_telegram_chat_id: data.alert_telegram_chat_id || '',
        unattr_alert_threshold_mb: data.unattr_alert_threshold_mb ?? 100,
        daily_report_time: data.daily_report_time || '09:00',
        daily_report_enabled: data.daily_report_enabled !== false,
        panel_skin: normalizeSkin(data.panel_skin),
        logo_url: data.logo_url || '',
        cf_token_configured: !!data.cf_token_configured,
        cf_token_prefix: data.cf_token_prefix || '',
        cf_api_token: '',
        cf_clear_token: false,
        cf_zone_name: data.cf_zone_name || '',
        cf_ttl: data.cf_ttl ?? 1,
        po0_rows: po0RowsFromEntries(data.po0_fw_entries),
        po0_fw_configured: !!data.po0_fw_configured,
        po0_clear_fw: false,
      }))
      return true
    } catch (err) {
      setError(err.message)
      return false
    } finally { setSaving(false) }
  }

  const uploadLogo = async (file) => {
    if (!file) return
    setLogoBusy(true)
    setError('')
    try {
      const fd = new FormData()
      fd.append('file', file)
      const res = await fetch('/api/settings/logo', { method: 'POST', body: fd, credentials: 'same-origin' })
      const ct = res.headers.get('content-type') || ''
      let data = null
      if (ct.includes('application/json')) {
        try { data = await res.json() } catch { data = null }
      }
      if (res.status === 401) {
        window.dispatchEvent(new CustomEvent('nf-unauthorized'))
        throw new Error('登录已过期，请重新登录')
      }
      if (!res.ok) throw new Error((data && data.error) || `上传失败（${res.status}）`)
      applyLogo(data.logo_url || '')
      toast('Logo 已更新')
    } catch (err) {
      setError(err.message)
      toast(err.message, 'error')
    } finally {
      setLogoBusy(false)
      if (fileRef.current) fileRef.current.value = ''
    }
  }

  const isTransientDown = (msg) => {
    const s = String(msg || '')
    return s.includes('502') || s.includes('503') || s.includes('504') || s.includes('网络错误')
  }

  const loadUpdate = (opts = {}) => {
    const q = []
    if (opts.refresh) q.push('refresh=1')
    if (opts.status) q.push('status=1')
    const qs = q.length ? `?${q.join('&')}` : ''
    return api.get(`/settings/update${qs}`).then(d => {
      setUpd(d)
      setUpdErr(d.check_error || '')
      return d
    }).catch(e => {
      // Panel restart (install.sh replace + systemd restart) makes Caddy/nginx
      // return 502 for a few seconds. Do not pin that as a red error.
      if (!isTransientDown(e.message)) setUpdErr(e.message)
      throw e
    })
  }

  useEffect(() => {
    loadUpdate().catch(() => {})
    return () => { if (pollRef.current) clearInterval(pollRef.current) }
  }, [])

  useEffect(() => {
    const running = upd?.update?.state === 'running'
    if (!running) {
      if (pollRef.current) { clearInterval(pollRef.current); pollRef.current = null }
      return
    }
    if (pollRef.current) return
    pollRef.current = setInterval(() => {
      loadUpdate({ status: true }).then(d => {
        const st = d?.update?.state
        if (st === 'success') {
          toast(`已升级到 ${d.update.target || d.current}`)
          applySession({ version: d.current })
        } else if (st === 'error') {
          toast(d.update.error || '升级失败', 'error')
        }
      }).catch(() => { /* 重启瞬间 502/断连，继续轮询 */ })
    }, 2500)
    return () => { if (pollRef.current) { clearInterval(pollRef.current); pollRef.current = null } }
  }, [upd?.update?.state])

  const checkUpdate = async () => {
    setUpdBusy(true)
    setUpdErr('')
    try {
      const d = await loadUpdate({ refresh: true })
      if (d.check_error) toast(d.check_error, 'error')
      else if (d.up_to_date) toast('已是最新版本')
      else if (d.latest) toast(`发现 ${d.latest}`)
    } catch (err) {
      toast(err.message, 'error')
    } finally { setUpdBusy(false) }
  }

  const startUpgrade = async () => {
    const target = upd?.latest || '最新版'
    if (!(await confirm({
      title: '升级面板',
      message: `将面板升级到 ${target}。过程中网页会短暂中断（约 10–30 秒），数据库和节点不会动。请不要关闭这个页面。`,
      confirmText: '立即升级',
    }))) return
    setUpdBusy(true)
    setUpdErr('')
    try {
      await api.post('/settings/update')
      toast('已开始升级，面板即将重启…', 'info')
      try {
        await loadUpdate({ status: true })
      } catch (err) {
        if (!isTransientDown(err.message)) throw err
      }
    } catch (err) {
      if (isTransientDown(err.message)) {
        toast('面板正在重启，请稍候…', 'info')
      } else {
        setUpdErr(err.message)
        toast(err.message, 'error')
      }
    } finally { setUpdBusy(false) }
  }

  const exportMigrate = async () => {
    if (migratePass.length < 8) {
      toast('请先设置至少 8 位的导出密码（搬家包内含全部凭证）', 'error')
      return
    }
    setMigrateBusy(true)
    setError('')
    try {
      const res = await fetch('/api/settings/migrate', { credentials: 'same-origin', headers: { 'X-Migrate-Passphrase': migratePass } })
      if (res.status === 401) {
        window.dispatchEvent(new CustomEvent('nf-unauthorized'))
        throw new Error('登录已过期，请重新登录')
      }
      if (!res.ok) {
        let msg = `导出失败（${res.status}）`
        const ct = res.headers.get('content-type') || ''
        if (ct.includes('application/json')) {
          try {
            const data = await res.json()
            if (data?.error) msg = data.error
          } catch { /* ignore */ }
        }
        throw new Error(msg)
      }
      const blob = await res.blob()
      const dispo = res.headers.get('content-disposition') || ''
      let name = 'kids-migrate.tgz'
      const m = /filename="?([^"]+)"?/i.exec(dispo)
      if (m) name = m[1]
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = name
      document.body.appendChild(a)
      a.click()
      a.remove()
      URL.revokeObjectURL(url)
      toast('加密搬家包已下载，密码请另行保管（导入时需要）')
    } catch (err) {
      setError(err.message)
      toast(err.message, 'error')
    } finally {
      setMigrateBusy(false)
    }
  }

  const importMigrate = async (file) => {
    if (!file) return
    if (migrateConfirmText.trim() !== '覆盖本机数据') {
      toast('请先在输入框里打「覆盖本机数据」', 'error')
      return
    }
    if (!(await confirm({
      title: '覆盖本机全部数据',
      message: '导入后本机现有用户、规则、流量、订阅口令都会被这份搬家包替换，无法撤销。面板会重启约 10 秒。',
      confirmText: '确认导入',
      danger: true,
    }))) {
      if (migrateFileRef.current) migrateFileRef.current.value = ''
      return
    }
    setMigrateBusy(true)
    setError('')
    try {
      const fd = new FormData()
      fd.append('file', file)
      fd.append('confirm', '覆盖本机数据')
      if (migrateImportPass) fd.append('passphrase', migrateImportPass)
      const res = await fetch('/api/settings/migrate', { method: 'POST', body: fd, credentials: 'same-origin' })
      const ct = res.headers.get('content-type') || ''
      let data = null
      if (ct.includes('application/json')) {
        try { data = await res.json() } catch { data = null }
      }
      if (res.status === 401) {
        window.dispatchEvent(new CustomEvent('nf-unauthorized'))
        throw new Error('登录已过期，请重新登录')
      }
      if (!res.ok) throw new Error((data && data.error) || `导入失败（${res.status}）`)
      toast(data?.message || '正在重启面板…', 'info')
      setTimeout(() => { window.location.reload() }, 8000)
    } catch (err) {
      if (isTransientDown(err.message)) {
        toast('面板正在重启，请稍候刷新', 'info')
        setTimeout(() => { window.location.reload() }, 8000)
      } else {
        setError(err.message)
        toast(err.message, 'error')
      }
    } finally {
      setMigrateBusy(false)
      if (migrateFileRef.current) migrateFileRef.current.value = ''
    }
  }

  const clearLogo = async () => {
    setLogoBusy(true)
    setError('')
    try {
      await api.del('/settings/logo')
      applyLogo('')
      toast('已恢复默认 Logo')
    } catch (err) {
      setError(err.message)
      toast(err.message, 'error')
    } finally { setLogoBusy(false) }
  }

  if (loading) return <Layout><Loading /></Layout>

  return (
    <Layout>
      <PageHeader title="系统设置" />
      <div className="card" style={{ maxWidth: 980 }}>
        <div className="flex items-center gap-1 px-4 pt-3 border-b border-line-soft">
          {TABS.map(t => (
            <button key={t.id} type="button" onClick={() => setTab(t.id)}
              className={`px-4 py-2.5 text-[13.5px] font-semibold border-b-2 -mb-px transition-colors ${
                tab === t.id ? 'border-[color:var(--brand-from)] text-ink' : 'border-transparent text-ink-mut hover:text-ink-soft'
              }`}>{t.label}</button>
          ))}
        </div>
        <div className="px-6 py-[26px]">
          {error && <div className="mb-4 px-3 py-2 bg-transparent border-[1.5px] border-rose-500/40 rounded-xl text-rose-700 dark:text-rose-300 text-sm">{error}</div>}
          {tab === 'update' && (
            <PanelUpdate
              upd={upd}
              version={version}
              busy={updBusy}
              err={updErr}
              onCheck={checkUpdate}
              onUpgrade={startUpgrade}
            />
          )}
          {tab === 'migrate' && (
            <MigratePanel
              busy={migrateBusy}
              confirmText={migrateConfirmText}
              setConfirmText={setMigrateConfirmText}
              migratePass={migratePass}
              setMigratePass={setMigratePass}
              migrateImportPass={migrateImportPass}
              setMigrateImportPass={setMigrateImportPass}
              fileRef={migrateFileRef}
              onExport={exportMigrate}
              onImport={importMigrate}
            />
          )}
          <form onSubmit={submit} className={(tab === 'update' || tab === 'migrate') ? 'hidden' : ''}>
            {tab === 'panel' && (
              <>
                <div className="flex items-start gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-2">面板 Logo</label>
                  <div className="flex-1">
                    <div className="flex items-center gap-4">
                      <BrandBadge src={form.logo_url} size={52} markClassName="w-[30px] h-[30px]" />
                      <div className="flex flex-wrap gap-2">
                        <button type="button" className="btn-secondary px-4" disabled={logoBusy}
                          onClick={() => fileRef.current?.click()}>
                          {logoBusy ? '处理中…' : '更换 Logo'}
                        </button>
                        {form.logo_url && (
                          <button type="button" className="btn-secondary px-4" disabled={logoBusy} onClick={clearLogo}>
                            恢复默认
                          </button>
                        )}
                      </div>
                    </div>
                    <input ref={fileRef} type="file" accept="image/png,image/jpeg,image/gif,image/webp,image/svg+xml"
                      className="hidden" onChange={e => uploadLogo(e.target.files?.[0])} />
                    <p className="text-[12px] text-ink-mut mt-2 m-0">png / jpg / svg / webp，最大 1MB。侧栏、登录页和浏览器标签会同步。</p>
                  </div>
                </div>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">面板地址</label>
                  <div className="flex-1 max-w-[560px]">
                    <input className="input-field w-full" type="text" placeholder="http://1.2.3.4:7788 或 https://panel.example.com" value={form.panel_url} onChange={e => set('panel_url', e.target.value)} />
                    <p className="text-[12px] text-ink-mut mt-1.5 m-0">节点升级会从该地址下载 agent。请带协议（http/https）；只写 IP:端口 时保存会自动补 http://。</p>
                  </div>
                </div>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">面板名称</label>
                  <input className="input-field max-w-[560px]" type="text" placeholder="nft" value={form.panel_name} onChange={e => set('panel_name', e.target.value)} />
                </div>
                <div className="flex items-start gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-2">面板外观</label>
                  <div className="flex-1">
                    <div className="flex flex-wrap gap-3">
                      {SKINS.map(sk => {
                        const on = form.panel_skin === sk.id
                        return (
                          <button
                            key={sk.id}
                            type="button"
                            onClick={() => {
                              set('panel_skin', sk.id)
                              applySkin(sk.id, false)
                            }}
                            className="text-left rounded-2xl p-3 min-w-[168px] transition-all cursor-pointer"
                            style={{
                              background: 'var(--color-surface)',
                              border: on ? '1.5px solid var(--brand-from)' : '1.5px solid var(--color-line)',
                              boxShadow: on ? '0 0 0 3px color-mix(in srgb, var(--brand-from) 16%, transparent)' : 'none',
                            }}
                          >
                            <div className="flex h-9 rounded-lg overflow-hidden border mb-2.5" style={{ borderColor: sk.swatch.line }}>
                              <span className="flex-1" style={{ background: sk.swatch.app }} />
                              <span className="w-[42%]" style={{ background: sk.swatch.surface }} />
                              <span className="w-3" style={{ background: sk.swatch.brand }} />
                            </div>
                            <div className="text-[13.5px] font-semibold text-ink">{sk.name}</div>
                            <div className="text-[12px] text-ink-mut mt-0.5">{sk.desc}</div>
                          </button>
                        )
                      })}
                    </div>
                    <p className="text-[12px] text-ink-mut mt-2 m-0">全局皮肤，登录页和所有用户一起换。点选可预览，保存后才对别人生效。航电会锁定深色，浅色/深色开关先让开；换回其他皮肤后，原来的深浅色还在。</p>
                  </div>
                </div>
                <div className="flex items-center gap-6">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">监控地址</label>
                  <div className="flex-1 max-w-[560px]">
                    <input className="input-field w-full" type="text" placeholder="https://monitor.example.com" value={form.monitor_url} onChange={e => set('monitor_url', e.target.value)} />
                    <p className="text-[12px] text-ink-mut mt-1.5 m-0">填 Komari 等独立监控面板的地址。保存后管理员侧栏会出现「主机监控」，新标签打开。留空则不显示。普通用户看不到。主机 CPU 和磁盘仍看这里，不进线路告警。</p>
                  </div>
                </div>
                <div className="flex items-start gap-6 mt-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-2">线路告警</label>
                  <div className="flex-1 max-w-[560px] space-y-3">
                    <input className="input-field w-full" type="text" placeholder="https://hooks.example.com/line" value={form.alert_webhook_url} onChange={e => set('alert_webhook_url', e.target.value)} />
                    <input
                      className="input-field w-full font-mono text-sm"
                      type="password"
                      autoComplete="new-password"
                      placeholder={form.alert_telegram_configured ? `Telegram 已配置（${form.alert_telegram_prefix}）· 留空不修改` : 'Telegram Bot Token'}
                      value={form.alert_telegram_token}
                      onChange={e => set('alert_telegram_token', e.target.value)}
                    />
                    <input className="input-field w-full font-mono text-sm" type="text" placeholder="Telegram Chat ID" value={form.alert_telegram_chat_id} onChange={e => set('alert_telegram_chat_id', e.target.value)} />
                    {form.alert_telegram_configured && (
                      <label className="flex items-center gap-2 text-[13px] text-ink-soft">
                        <input type="checkbox" checked={!!form.alert_clear_telegram} onChange={e => set('alert_clear_telegram', e.target.checked)} />
                        清除已保存的 Bot Token
                      </label>
                    )}
                    <p className="text-[12px] text-ink-mut m-0">节点离线超过 1 分钟、恢复在线、同步失败时通知。Webhook 收 JSON，Telegram 收同一句中文。留空则不发。不采集主机 CPU 和磁盘。</p>
                  </div>
                </div>
                <div className="flex items-start gap-6 mt-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-2">未归属告警</label>
                  <div className="flex-1 max-w-[560px]">
                    <div className="flex items-center gap-2">
                      <input className="input-field w-[140px]" type="number" min="1" step="1"
                        value={form.unattr_alert_threshold_mb} onChange={e => set('unattr_alert_threshold_mb', e.target.value)} />
                      <span className="text-[13px] text-ink-soft">MB / 小时</span>
                    </div>
                    <p className="text-[12px] text-ink-mut mt-1.5 m-0">某节点最近 1 小时新增未归属流量超过该阈值时，通过上方通道发一条告警（写明节点与原因）；增量归零持续 1 小时后发恢复通知。对账明细见「流量对账」页。</p>
                  </div>
                </div>
                <div className="flex items-start gap-6 mt-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-2">客户日报</label>
                  <div className="flex-1 max-w-[560px] space-y-3">
                    <div className="flex items-center gap-3 flex-wrap">
                      <button type="button" role="switch" aria-checked={form.daily_report_enabled}
                        className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors ${form.daily_report_enabled ? 'bg-[color:var(--brand-from)]' : 'bg-gray-600'}`}
                        onClick={() => set('daily_report_enabled', !form.daily_report_enabled)}>
                        <span className={`inline-block h-4 w-4 transform rounded-full bg-white transition-transform ${form.daily_report_enabled ? 'translate-x-6' : 'translate-x-1'}`} />
                      </button>
                      <span className="text-[13px] text-ink-soft">每天</span>
                      <input className="input-field w-[110px]" type="time" value={form.daily_report_time} onChange={e => set('daily_report_time', e.target.value)} />
                      <span className="text-[13px] text-ink-soft">发送（北京时间）</span>
                      <button type="button" className="btn-secondary text-xs" disabled={reportBusy} onClick={runReportNow}>{reportBusy ? '生成中…' : '立即生成一份'}</button>
                    </div>
                    <p className="text-[12px] text-ink-mut m-0">一条消息汇总四类客户：7 天内到期未续、本周期流量已用 ≥80%、今日新增已停（过期/超额）、昨日跑量异常。没配推送通道时日报只存下面记录里，不会假装发过。</p>
                    <DailyReportList reports={reports} />
                  </div>
                </div>
              </>
            )}

            {tab === 'po0' && (
              <Po0Panel form={form} set={set} saving={saving} onSave={submit} toast={toast} confirm={confirm} />
            )}

            {tab === 'forward' && (
              <>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">显示倍率</label>
                  <button type="button" role="switch" aria-checked={form.show_rate_to_user}
                    className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors ${form.show_rate_to_user ? 'bg-[color:var(--brand-from)]' : 'bg-gray-600'}`}
                    onClick={() => set('show_rate_to_user', !form.show_rate_to_user)}>
                    <span className={`inline-block h-4 w-4 transform rounded-full bg-white transition-transform ${form.show_rate_to_user ? 'translate-x-6' : 'translate-x-1'}`} />
                  </button>
                  <span className="text-[13px] text-ink-mut">向普通用户展示节点/链路倍率</span>
                </div>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">只记账本</label>
                  <button type="button" role="switch" aria-checked={!!form.traffic_ledger_only}
                    className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors ${form.traffic_ledger_only ? 'bg-[color:var(--brand-from)]' : 'bg-gray-600'}`}
                    onClick={() => set('traffic_ledger_only', !form.traffic_ledger_only)}>
                    <span className={`inline-block h-4 w-4 transform rounded-full bg-white transition-transform ${form.traffic_ledger_only ? 'translate-x-6' : 'translate-x-1'}`} />
                  </button>
                  <span className="text-[13px] text-ink-mut">流量只写账本。旧列已经删除，这个开关不再改变配额。精确到小时的统计从迁移日开始，更早的只有总额。</span>
                </div>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">TCP 连接池</label>
                  <input className="input-field w-[100px]" type="number" min="0" max="64" value={form.pool_size} onChange={e => set('pool_size', e.target.value)} />
                  <span className="text-[13px] text-ink-mut">每端口预建立连接数（0 = 禁用，默认 4）</span>
                </div>
                <div className="flex items-center gap-6">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">离线租约</label>
                  <input className="input-field w-[100px]" type="number" min="1" max="168" value={form.panel_lease_hours} onChange={e => set('panel_lease_hours', e.target.value)} />
                  <span className="text-[13px] text-ink-mut">小时。面板连不上超过此时长，转发节点自动关入口（默认 24，最长 7 天）</span>
                </div>
              </>
            )}

            {tab === 'autoswitch' && (
              <>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">自动切换</label>
                  <button type="button" role="switch" aria-checked={!!form.asw_enabled}
                    className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors ${form.asw_enabled ? 'bg-[color:var(--brand-from)]' : 'bg-gray-600'}`}
                    onClick={() => set('asw_enabled', !form.asw_enabled)}>
                    <span className={`inline-block h-4 w-4 transform rounded-full bg-white transition-transform ${form.asw_enabled ? 'translate-x-6' : 'translate-x-1'}`} />
                  </button>
                  <span className="text-[13px] text-ink-mut">全局总开关，默认关。关着时仍持续采样观察（拓扑延迟、段分数照常更新），但不做任何自动切换；线路组仍可手动切换。</span>
                </div>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">用户拓扑</label>
                  <button type="button" role="switch" aria-checked={!!form.asw_user_topology_enabled}
                    className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors ${form.asw_user_topology_enabled ? 'bg-[color:var(--brand-from)]' : 'bg-gray-600'}`}
                    onClick={() => set('asw_user_topology_enabled', !form.asw_user_topology_enabled)}>
                    <span className={`inline-block h-4 w-4 transform rounded-full bg-white transition-transform ${form.asw_user_topology_enabled ? 'translate-x-6' : 'translate-x-1'}`} />
                  </button>
                  <span className="text-[13px] text-ink-mut">默认开。关掉后，用户在自己的门户里看不到「网络拓扑」入口，拓扑页面和接口也打不开；管理员这边不受影响。保存后立即生效。</span>
                </div>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">线路变差报警</label>
                  <button type="button" role="switch" aria-checked={!!form.asw_seg_alert_enabled}
                    className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors ${form.asw_seg_alert_enabled ? 'bg-[color:var(--brand-from)]' : 'bg-gray-600'}`}
                    onClick={() => set('asw_seg_alert_enabled', !form.asw_seg_alert_enabled)}>
                    <span className={`inline-block h-4 w-4 transform rounded-full bg-white transition-transform ${form.asw_seg_alert_enabled ? 'translate-x-6' : 'translate-x-1'}`} />
                  </button>
                  <span className="text-[13px] text-ink-mut">默认开。任意一段连续拥挤或不通达到下面周期数时，走节点报警的 webhook / Telegram 通道发一条；恢复正常再发一条。与自动切换总开关无关，关着切换也会报警。</span>
                </div>
                {[
                  ['asw_probe_interval_s', '探测周期', '秒（15-120）。每周期对已部署段与出口腿采样一次'],
                  ['asw_margin', '切换裕度', '分（1-100）。候选分数至少高出当前链这么多才做质量切换'],
                  ['asw_confirm_cycles', '确认周期', '个（1-20）。当前链连续拥挤这么多周期才确认劣化'],
                  ['asw_min_dwell_s', '最小驻留', '秒。一次切换后至少驻留这么久才允许质量切换'],
                  ['asw_cooldown_s', '质量冷却', '秒。质量切换后的冷却时间'],
                  ['asw_hard_cooldown_s', '硬切冷却', '秒。硬故障切换后的冷却时间，防连环跳'],
                  ['asw_max_chains', '候选上限', '条（2-20）。每个线路组最多几条候选链'],
                  ['asw_rate_per_min', '每分钟上限', '次。全系统每分钟最多执行几次切换'],
                  ['asw_rate_per_hour', '每小时上限', '次。全系统每小时最多执行几次切换'],
                  ['asw_seg_alert_cycles', '报警周期', '个（1-20）。一段连续拥挤/不通这么多采样周期才触发线路变差报警'],
                  ['asw_seg_alert_cooldown_s', '报警冷却', '秒（60-86400）。同段报警后这么久内不重复发，防轰炸'],
                ].map(([key, label, hint]) => (
                  <div key={key} className="flex items-center gap-6 mb-[22px]">
                    <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">{label}</label>
                    <input className="input-field w-[100px]" type="number" value={form[key]} onChange={e => set(key, e.target.value)} />
                    <span className="text-[13px] text-ink-mut">{hint}</span>
                  </div>
                ))}
                <div className="text-[13px] text-ink-mut leading-relaxed">
                  质量切换另有熔断保护：单组 24 小时内质量切换达 4 次会自动锁定并报警。参数改动下一周期生效，不需要重启面板。
                </div>
              </>
            )}

            {tab === 'cloudflare' && (
              <>
                <div className="flex items-start gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-2">API Token</label>
                  <div className="flex-1 max-w-[560px]">
                    <input
                      className="input-field w-full font-mono text-sm"
                      type="password"
                      autoComplete="new-password"
                      placeholder={form.cf_token_configured ? `已配置（${form.cf_token_prefix}）· 留空不修改` : '粘贴 Zone.DNS Edit 权限的 Token'}
                      value={form.cf_api_token}
                      onChange={e => set('cf_api_token', e.target.value)}
                      disabled={form.cf_clear_token}
                    />
                    <div className="flex items-center gap-3 mt-2">
                      <label className="inline-flex items-center gap-1.5 text-[12px] text-ink-soft cursor-pointer">
                        <input type="checkbox" checked={form.cf_clear_token}
                          onChange={e => set('cf_clear_token', e.target.checked)} />
                        清除已保存的 Token
                      </label>
                      {form.cf_token_configured && !form.cf_clear_token && (
                        <span className="text-[12px] text-[color:var(--brand-from)] font-semibold">已配置</span>
                      )}
                    </div>
                  </div>
                </div>
                <div className="flex items-center gap-6 mb-[22px]">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">默认 Zone</label>
                  <div className="flex-1 max-w-[560px]">
                    <input className="input-field w-full font-mono" type="text" placeholder="example.com"
                      value={form.cf_zone_name} onChange={e => set('cf_zone_name', e.target.value)} />
                  </div>
                </div>
                <div className="flex items-center gap-6">
                  <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft">TTL</label>
                  <input className="input-field w-[100px]" type="number" min="1" value={form.cf_ttl}
                    onChange={e => set('cf_ttl', e.target.value)} />
                  <span className="text-[13px] text-ink-mut">秒；1 = Cloudflare Auto</span>
                </div>
              </>
            )}

            <div className="flex items-center gap-4 mt-[26px] pt-[18px] border-t border-line-soft">
              <button type="submit" disabled={saving} className="btn-primary">{saving ? '保存中…' : '保存设置'}</button>
            </div>
          </form>
          {tab === 'cloudflare' && (
            <CFRecordsPanel enabled={!!form.cf_token_configured && !form.cf_clear_token} zoneName={form.cf_zone_name} />
          )}
        </div>
      </div>
    </Layout>
  )
}

const PO0_FW_HOST = '124.221.69.228'
const PO0_CLASH_RULE = 'IP-CIDR,124.221.69.228/32,DIRECT,no-resolve'
const PO0_V2RAYN_RULE = `{
  "type": "field",
  "ip": ["124.221.69.228/32"],
  "outboundTag": "direct"
}`

function Po0Code({ children }) {
  return <code className="font-mono text-[12px] text-ink-soft">{children}</code>
}

function Po0Steps({ start, children }) {
  return (
    <ol start={start} className="m-0 mb-4 list-decimal space-y-1.5 pl-5 text-[13px] leading-relaxed text-ink-mut">
      {children}
    </ol>
  )
}

function Po0Pre({ children }) {
  return (
    <pre className="m-0 mb-4 overflow-x-auto whitespace-pre-wrap break-all rounded-[10px] border border-line bg-raised px-3 py-2.5 font-mono text-[12px] leading-relaxed text-ink-soft">{children}</pre>
  )
}

function Po0WhitelistView({ machine, busy }) {
  if (!machine) {
    if (busy) return <p className="text-[12px] text-ink-mut m-0 mt-1">正在读取白名单…</p>
    return null
  }
  if (machine.error) {
    return <p className="text-[12px] text-rose-700 dark:text-rose-300 m-0 mt-1">{machine.error}</p>
  }
  const entries = machine.entries || []
  const count = Number.isInteger(machine.count) ? machine.count : entries.length
  const hasLimit = machine.limit !== null && machine.limit !== undefined
  return (
    <div className="mt-1.5 rounded-[10px] border border-line bg-raised px-3 py-2">
      <div className="mb-1 flex items-center justify-between gap-2 text-[12px] text-ink-soft">
        <span>白名单</span>
        <span className="font-mono">{hasLimit ? `${count} / ${machine.limit}` : String(count)}</span>
      </div>
      {machine.enabled === false && (
        <p className="text-[12px] text-ink-mut m-0 mb-1">这台防火墙未开启。</p>
      )}
      {!hasLimit && (
        <p className="text-[12px] text-ink-mut m-0 mb-1">这台没有返回槽位上限。</p>
      )}
      {entries.length === 0 ? (
        <p className="text-[12px] text-ink-mut m-0">还没有白名单。</p>
      ) : (
        <ul className="m-0 list-none space-y-1 p-0">
          {entries.map((entry, index) => (
            <li key={`${entry.ip}-${index}`} className="flex items-center justify-between gap-2 font-mono text-[12px] text-ink-soft">
              <span className="min-w-0 break-all">
                {entry.ip}
                {entry.place ? <span className="ml-2 font-sans text-ink-mut">{entry.place}</span> : null}
              </span>
              {(entry.slot === 0 || Number.isInteger(entry.slot)) && (
                <span className="shrink-0 font-sans text-ink-mut">槽位 {entry.slot}</span>
              )}
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

function Po0Panel({ form, set, saving, onSave, toast, confirm }) {
  const rows = form.po0_rows || []
  const [busy, setBusy] = useState(false)
  const [lists, setLists] = useState(null)
  const [listBusy, setListBusy] = useState(false)
  const [listErr, setListErr] = useState('')
  const [listTick, setListTick] = useState(0)
  const listSeq = useRef(0)
  const savedKey = rows.map(r => r.keepName).filter(Boolean).join('\n')

  useEffect(() => {
    if (!savedKey) {
      setLists(null)
      setListErr('')
      return
    }
    const seq = ++listSeq.current
    let cancel = false
    setListBusy(true)
    setListErr('')
    api.get('/settings/po0-whitelist').then(data => {
      if (cancel || seq !== listSeq.current) return
      setLists(Array.isArray(data && data.machines) ? data.machines : [])
    }).catch(err => {
      if (cancel || seq !== listSeq.current) return
      setListErr((err && err.message) || '读取失败')
    }).finally(() => {
      if (!cancel && seq === listSeq.current) setListBusy(false)
    })
    return () => { cancel = true }
  }, [savedKey, listTick])
  const patch = (key, field, value) => {
    set('po0_rows', rows.map(r => (r.key === key ? { ...r, [field]: value } : r)))
  }
  const remove = (key) => set('po0_rows', rows.filter(r => r.key !== key))
  const hasPinned = rows.some(rowLooksPinned)
  const hasPhone = rows.some(r => r.inModule && (r.keepName || r.token.trim() || r.name.trim()))

  const issue = async (rotate, clashCopy, v2raynCopy) => {
    if (rotate && !(await confirm({
      title: '更换模块链接',
      message: '旧链接马上失效。手机上已经安装的模块要重新装一次。OpenWrt 和路由器上的定时任务也要换成新命令。',
      confirmText: '更换',
    }))) return
    setBusy(true)
    try {
      if (!(await onSave())) return
      const data = await api.post('/settings/po0-module', {
        rotate: !!rotate,
        clash_copy: !!clashCopy,
        v2rayn_copy: !!v2raynCopy,
      })
      return data
    } catch (err) {
      toast(err.message, 'error')
      return null
    } finally {
      setBusy(false)
    }
  }

  const copyText = async (text, okText) => {
    if (!text) {
      toast('这一项还没有可复制的内容', 'error')
      return
    }
    try {
      await copyToClipboard(text)
      toast(okText)
    } catch (err) {
      toast(err.message || '复制失败', 'error')
    }
  }

  const copyField = async (rotate, field, okText) => {
    const data = await issue(rotate)
    const text = data && data[field]
    if (!text) {
      if (data) toast('这一项还没有可复制的内容', 'error')
      return
    }
    try {
      await copyToClipboard(text)
      toast(okText)
    } catch (err) {
      toast(err.message || '复制失败', 'error')
    }
  }

  return (
    <div className="space-y-8">
      <div>
        <div className="mb-1.5 flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-[15px] font-semibold text-ink m-0">加白凭证</h3>
          <button
            type="button"
            className="btn-secondary px-3 text-xs"
            disabled={listBusy || !savedKey}
            onClick={() => setListTick(n => n + 1)}
          >{listBusy ? '读取中…' : '刷新'}</button>
        </div>
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">一台一行。机器名用来区分，例如广州入口、华东。凭证从这台机器的防火墙卡片复制，每台不一样。家宽钉槽位写在凭证后面，如 pgnfw_…@0。保存后只显示机器名和掩码。已保存的每台下面列出当前白名单，网段按 /24，后面是这段地址的地点，钉住的带槽位号，条数用这台自己返回的上限。这一栏只读，面板不会代发。</p>
        {listErr && (
          <p className="text-[12px] text-rose-700 dark:text-rose-300 m-0 mb-3">{listErr}</p>
        )}
        {rows.map(row => (
          <div key={row.key} className="mb-3">
            <div className="flex flex-wrap items-center gap-2">
              <input
                className="input-field w-[148px]"
                type="text"
                placeholder="机器名"
                value={row.name}
                disabled={form.po0_clear_fw}
                onChange={e => patch(row.key, 'name', e.target.value)}
              />
              <input
                className="input-field flex-1 min-w-[220px] font-mono text-sm"
                type="password"
                autoComplete="new-password"
                placeholder={row.keepName
                  ? `已保存（${row.prefix}${row.slot === 0 || row.slot ? ` · 槽位 ${row.slot}` : ''}）· 留空不修改`
                  : 'pgnfw_…'}
                value={row.token}
                disabled={form.po0_clear_fw}
                onChange={e => patch(row.key, 'token', e.target.value)}
              />
              <label className="inline-flex items-center gap-1.5 text-[12px] text-ink-soft whitespace-nowrap">
                <input
                  type="checkbox"
                  checked={!!row.inModule}
                  disabled={form.po0_clear_fw}
                  onChange={e => patch(row.key, 'inModule', e.target.checked)}
                />
                写入手机
              </label>
              <button type="button" className="text-xs text-ink-mut hover:text-ink" disabled={form.po0_clear_fw} onClick={() => remove(row.key)}>删除</button>
            </div>
            {row.inModule && rowLooksPinned(row) && (
              <p className="text-[12px] text-rose-700 dark:text-rose-300 m-0 mt-1">这台钉了槽位。写进手机会把家宽地址顶掉。</p>
            )}
            {row.keepName && (
              <Po0WhitelistView
                machine={(lists || []).find(item => item.name === row.keepName) || null}
                busy={listBusy && !(lists || []).some(item => item.name === row.keepName)}
              />
            )}
          </div>
        ))}
        <div className="flex flex-wrap items-center gap-3 mt-1">
          <button
            type="button"
            className="btn-secondary px-3 text-xs"
            disabled={form.po0_clear_fw || rows.length >= 8}
            onClick={() => set('po0_rows', [...rows, blankPo0Row()])}
          >加一台</button>
          {form.po0_fw_configured && (
            <label className="inline-flex items-center gap-1.5 text-[12px] text-ink-soft cursor-pointer">
              <input type="checkbox" checked={!!form.po0_clear_fw} onChange={e => set('po0_clear_fw', e.target.checked)} />
              清除全部
            </label>
          )}
        </div>
      </div>

      <div>
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">加白怎么提交</h3>
        <p className="text-[13px] text-ink-mut m-0 leading-relaxed">
          下面每种软件都要先让本机直连 <Po0Code>{PO0_FW_HOST}</Po0Code>，再向这个地址 POST 一次。防火墙记下的是这次请求的来源地址，按 /24 记。同一段里换 IP 不用重新占位置。换了 Wi-Fi、蜂窝或宽带重拨，公网段变了，要再提交一次。白名单写满后会挤掉最旧的地址，被挤出后也要再提交。请求进了代理，记下的是节点出口，这台设备仍然进不去。加白接口要 POST，浏览器地址栏打开不算提交。面板不会代发。钉了槽位的家宽凭证只在路由器上提交。同一条凭证再写进手机、po0-clash 或 V2rayN，会把家里钉住的地址顶掉。
        </p>
      </div>

      <div>
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">手机小火箭</h3>
        <Po0Steps>
          <li>在上面勾选要加白的机器的「写入手机」，然后保存设置。没勾的机器不会进模块。钉了槽位的家宽不要勾。</li>
          <li>「面板」页先填写面板地址。手机浏览器要能打开这个地址，模块才能装上。</li>
          <li>点「安装到小火箭」。手机没有跳进小火箭时，改点「复制安装链接」。打开小火箭的「配置」，找到「模块」，点加号，选从 URL 安装，粘贴链接。</li>
          <li>装完不要打开模块改文字，也不用改底部开关。模块已经把官方地址排出代理和隧道，全局路由也会从手机自己的网卡出去。</li>
          <li>模块列表里如果出现两条同名的，关掉旧的那条，只留刚装上的。</li>
          <li>打开小火箭开关。切换 Wi-Fi 或蜂窝时会马上加一次，之后每 10 分钟再加一次。成功通知是 <Po0Code>1/1 · 出口</Po0Code>，后面跟着手机自己的公网 IP。没有马上弹出通知，把开关关一下再打开。</li>
          <li>通知里如果写着请求仍走了代理，或出现错误 310，再点一次「安装到小火箭」。等 10 分钟只会更新脚本，不会换上新的隧道排除。面板升级后也要再点一次安装。</li>
          <li>安装链接不要发给别人。点「更换链接」后旧链接马上失效，手机要重装。OpenWrt 和路由器上的定时命令也要换成新的。</li>
        </Po0Steps>
        {!form.panel_url.trim() && (
          <p className="text-[13px] text-rose-700 dark:text-rose-300 m-0 mb-3">先在「面板」页填写面板地址。手机要能打开这个地址，才能装上模块。</p>
        )}
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            className="btn-primary"
            disabled={saving || busy || form.po0_clear_fw || !hasPhone}
            onClick={async () => {
              const data = await issue(false)
              if (!data?.shadowrocket_url) return
              window.location.href = data.shadowrocket_url
              toast('若没有打开小火箭，改用复制安装链接')
            }}
          >安装到小火箭</button>
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy || form.po0_clear_fw || !hasPhone}
            onClick={() => copyField(false, 'module_url', '已复制安装链接。到小火箭的模块里，从 URL 安装')}
          >复制安装链接</button>
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy || form.po0_clear_fw || !form.po0_fw_configured}
            onClick={async () => {
              const data = await issue(true)
              const text = data?.module_url || data?.router_cmd
              if (!text) return
              try {
                await copyToClipboard(text)
                toast(data.module_url ? '已更换并复制新链接。手机上的旧模块要重装，OpenWrt 也要换新命令' : '已更换并复制新的路由器命令')
              } catch (err) {
                toast(err.message || '复制失败', 'error')
              }
            }}
          >更换链接</button>
        </div>
      </div>

      <div>
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">Clash</h3>
        <Po0Steps>
          <li>点「复制直连规则」。Clash、Mihomo、Clash Verge、OpenClash 都用这一条。</li>
          <li>打开正在使用的配置。Clash Verge 在配置上点编辑文件，或用覆写把规则插到最前。Mihomo 打开当前配置。OpenClash 到覆写设置里的自定义规则。</li>
          <li>手改 YAML 时，在 <Po0Code>rules:</Po0Code> 的下一行写上下面这一行，横杠和空格保留。自定义规则框如果是一行一条、没有 <Po0Code>rules:</Po0Code>，就贴复制出来的那一行。</li>
        </Po0Steps>
        <Po0Pre>{`rules:\n  - ${PO0_CLASH_RULE}`}</Po0Pre>
        <Po0Steps start={4}>
          <li>保存并重新加载配置。运行模式选规则。选全局时这条规则不生效，加白会进节点。</li>
          <li>开了 TUN 也要把这条放在最前面。TUN 会把访问送进核心，核心按这条从本机网卡发出。</li>
          <li>OpenClash 还要在插件设置里打开「绕过本机」。不打开时，路由器自己发出的加白仍会进代理。</li>
          <li>规则只负责直连。Windows、macOS、Android 再点「复制 po0-clash 凭证」，打开 po0-clash 的「po0 加白」，整段贴上，打开自动加白。Android 第一次打开后，把 VPN 关掉再开一次。</li>
          <li>这台电脑没有 po0-clash 时，先确认直连规则已经生效，再执行下面 V2rayN 一节复制的加白命令。</li>
          <li>钉了槽位的家宽不要贴进 po0-clash。凭证不要发给别人。</li>
        </Po0Steps>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy}
            onClick={() => copyText(PO0_CLASH_RULE, '已复制。放到规则最前面')}
          >复制直连规则</button>
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy || form.po0_clear_fw || !hasPhone}
            onClick={async () => {
              const data = await issue(false, true)
              const text = data && data.clash_tokens
              if (!text) {
                if (data) toast('没有可复制到 po0-clash 的凭证', 'error')
                return
              }
              try {
                await copyToClipboard(text)
                toast('已复制。贴到 po0-clash 的加白页，不要发给别人')
              } catch (err) {
                toast(err.message || '复制失败', 'error')
              }
            }}
          >复制 po0-clash 凭证</button>
        </div>
      </div>

      <div>
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">V2rayN</h3>
        <Po0Steps>
          <li>V2rayN 没有小火箭那种模块。要先加一条直连路由，再在这台电脑上 POST 加白。</li>
          <li>打开 V2rayN，点「设置」→「路由设置」。</li>
          <li>看主界面当前选中的路由。带「全局」的预设会盖掉后面加的直连，改用一套可以编辑的规则路由。</li>
          <li>在路由设置里选中正在使用的那一套。它锁着不能改时，先复制一套，保存后回到主界面，把路由下拉改成复制出来的那一套。</li>
          <li>添加一条规则。IP 填 <Po0Code>{PO0_FW_HOST}</Po0Code>，出站填 <Po0Code>direct</Po0Code>。域名、端口、协议、进程都留空，启用勾上。</li>
          <li>用上移把它放到第一条。规则从上往下匹配，放下面会被别的规则先接走。</li>
          <li>保存后重新加载配置，或把核心停一下再启动。主界面的路由下拉要停在刚改的那一套。</li>
          <li>开了 Tun 模式时，这条直连仍要在最上面。Tun 会把访问送进核心，核心按这条从本机网卡出去。只关系统代理不够。</li>
          <li>手改路由 JSON 时，把下面这段放在 <Po0Code>rules</Po0Code> 数组的第一项。出站标签用已有的 <Po0Code>direct</Po0Code>。</li>
        </Po0Steps>
        <Po0Pre>{PO0_V2RAYN_RULE}</Po0Pre>
        <Po0Steps start={10}>
          <li>点「复制 Windows 加白命令」。在这台电脑打开 PowerShell 或 cmd，整段粘贴回车。命令形如 <Po0Code>{`curl.exe -fsS --noproxy "*" --max-time 20 -X POST "https://${PO0_FW_HOST}/api/firewall/凭证/add"`}</Po0Code>。凭证带槽位时，按钮会自动加上 <Po0Code>?slot=</Po0Code>。</li>
          <li>macOS 或 Linux 点另一条按钮。它把 <Po0Code>curl.exe</Po0Code> 换成 <Po0Code>curl</Po0Code>，其余相同。</li>
          <li><Po0Code>--noproxy "*"</Po0Code> 让这次 POST 不走系统代理。Tun 仍靠上面的直连规则出网卡。</li>
          <li>看返回里的 <Po0Code>currentIp</Po0Code>。它是 /24，应和这台电脑现在的公网地址在同一段。<Po0Code>whitelist</Po0Code> 里能看到这一段。对上的是节点出口时，回到路由那几步，请求还在走代理。</li>
          <li>命令只用勾了「写入手机」的凭证。钉了槽位的家宽用 OpenWrt 或下面的路由器命令。</li>
          <li>换了网络，或地址被别的设备挤出后，再执行一次。想每 10 分钟自动跑：把命令存成 <Po0Code>po0-add.bat</Po0Code>，一行一条。打开任务计划程序，创建任务，触发器按每天并重复间隔 10 分钟、持续时间无限期。操作启动这个 bat。条件里取消「只有在计算机使用交流电源时才启动」。保存后右键运行一次，再到防火墙卡片核对来源地址。</li>
          <li>命令和 bat 里有凭证，不要发给别人，也不要放进共享目录。</li>
        </Po0Steps>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy}
            onClick={() => copyText(PO0_FW_HOST, '已复制。填到路由规则的 IP')}
          >复制直连地址</button>
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy}
            onClick={() => copyText(PO0_V2RAYN_RULE, '已复制。放到路由 JSON 的 rules 最前面')}
          >复制路由片段</button>
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy || form.po0_clear_fw || !hasPhone}
            onClick={async () => {
              const data = await issue(false, false, true)
              const text = data && data.v2rayn_cmd
              if (!text) {
                if (data) toast('没有可复制的加白命令', 'error')
                return
              }
              await copyText(text, '已复制。在这台电脑的 PowerShell 或 cmd 里整段粘贴，不要发给别人')
            }}
          >复制 Windows 加白命令</button>
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy || form.po0_clear_fw || !hasPhone}
            onClick={async () => {
              const data = await issue(false, false, true)
              const text = data && data.v2rayn_cmd
              if (!text) {
                if (data) toast('没有可复制的加白命令', 'error')
                return
              }
              await copyText(text.replaceAll('curl.exe', 'curl'), '已复制。在 macOS 或 Linux 终端里整段粘贴，不要发给别人')
            }}
          >复制 macOS / Linux 加白命令</button>
        </div>
        {!hasPhone && (
          <p className="text-[13px] text-rose-700 dark:text-rose-300 m-0 mt-3">先勾选「写入手机」并保存，才能复制加白命令。</p>
        )}
      </div>

      <div>
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">OpenWrt</h3>
        <Po0Steps>
          <li>先保存要加白的机器。这条命令会给全部已保存的机器加白，钉了槽位的保持钉住，没钉的按普通白名单写入。</li>
          <li>「面板」页填写面板地址。路由器要能打开这个地址，定时任务才能装上。</li>
          <li>软路由开着 PassWall 时，先到「服务 → PassWall → 基本设置」，关掉「本机代理」，保存并应用。这一项只影响路由器自己发出的请求，手机和电脑照常走 PassWall。PassWall 2 的「本机代理」默认经常是开的。必须开着本机代理时，在分流规则最前面加一条，IP 填 <Po0Code>{PO0_FW_HOST}</Po0Code>，目标选直连。运行模式是全局时，没有这条，加白会进节点。</li>
          <li>PassWall 和 OpenClash 不要同时开。只用 OpenClash 时，打开「绕过本机」，并把 Clash 那条直连规则放在规则最前面。否则定时加白仍会从节点出去。</li>
          <li>点「复制安装命令」。SSH 登录软路由，把整行粘贴进去执行。不要拆成几段。命令本身不会退出 SSH。</li>
          <li>执行完会装上 <Po0Code>/usr/bin/po0fw</Po0Code>，并写入每 10 分钟的 cron。WAN 或 PPPoE 重连后大约 5 秒会再加一次。第一次执行结束时已经加过一次白。</li>
          <li>再执行 <Po0Code>cat /tmp/po0fw.log</Po0Code>。成功时能看到返回里的 <Po0Code>whitelist</Po0Code> 和 <Po0Code>currentIp</Po0Code>。<Po0Code>currentIp</Po0Code> 应是路由器现在的公网段。对上的是节点出口时，本机代理还在接管，回到 PassWall 那一步，改完再执行一次 <Po0Code>/usr/bin/po0fw</Po0Code>。</li>
          <li>以后只改凭证或机器名，不用重装。下一次定时会向面板要新凭证。点过「更换链接」后，旧命令失效，要重新复制再执行一次。</li>
          <li>这段白名单只覆盖从这台软路由网卡直接出去的连接。局域网设备被 PassWall 送到远程节点、再由节点去连防火墙时，记下的是节点地址。那种线路把加白放在出口那台机器上。</li>
          <li>安装命令不要发给别人。</li>
        </Po0Steps>
        {!form.panel_url.trim() && (
          <p className="text-[13px] text-rose-700 dark:text-rose-300 m-0 mb-3">先在「面板」页填写面板地址。路由器要能打开这个地址。</p>
        )}
        <button
          type="button"
          className="btn-secondary"
          disabled={saving || busy || form.po0_clear_fw || !form.po0_fw_configured}
          onClick={() => copyField(false, 'openwrt_cmd', '已复制。到 OpenWrt 上整行执行')}
        >复制安装命令</button>
      </div>

      {hasPinned && (
        <div>
          <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">其他路由器</h3>
          <Po0Steps>
            <li>OpenWrt 用上面的安装命令。这台是别的系统，并且上面有钉了槽位的机器时，用这一行。命令里只有钉了槽位的机器。</li>
            <li>SSH 登录这台家宽路由器，整行粘贴执行。它只提交加白，不会退出 SSH，请求不走代理。</li>
            <li>要自动跑，把同一行放进 cron，每 10 分钟一次。行首加上 <Po0Code>*/10 * * * *</Po0Code>，行尾加上 <Po0Code>{'>/tmp/po0fw.log 2>&1'}</Po0Code>。</li>
            <li>改了凭证后，重新复制，替换 cron 里的旧行。更换链接后旧命令失效。</li>
            <li>命令不要发给别人。没钉槽位的机器用上面的手机、Clash 或 V2rayN。</li>
          </Po0Steps>
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy || form.po0_clear_fw}
            onClick={() => copyField(false, 'router_cmd', '已复制。到家宽路由器上执行')}
          >复制路由器命令</button>
        </div>
      )}
    </div>
  )
}

function backupKeySource(src, file) {
  if (src === 'env') return '环境变量 NFT_SUB_TOKEN_KEY。它优先于文件；搬家之后要保持同一把密钥，或取消这个变量。'
  if (src === 'file') return `数据目录里的 ${file || 'sub_token.key'}。每天的数据库快照不含这把密钥，搬家包会带上。`
  if (src === 'ephemeral') return '仅本次进程内存。'
  return '尚未初始化。'
}

function MigratePanel({ busy, confirmText, setConfirmText, migratePass, setMigratePass, migrateImportPass, setMigrateImportPass, fileRef, onExport, onImport }) {
  const [backup, setBackup] = useState(null)
  const [backupErr, setBackupErr] = useState('')

  useEffect(() => {
    let cancelled = false
    api.get('/settings/backup').then((d) => {
      if (!cancelled) setBackup(d)
    }).catch((err) => {
      if (!cancelled) setBackupErr(err.message || '读取备份状态失败')
    })
    return () => { cancelled = true }
  }, [])

  return (
    <div className="space-y-8">
      <div>
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">本地备份</h3>
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">
          面板定时把数据库留在本机 backups 目录。这里只说明怎么恢复，不会在页面里覆盖正在使用的库。备份与搬家包都包含全部凭证（节点 Token 为哈希，但订阅密钥与加密设置的解开能力都在其中），请按机密文件保管，不要外传。
        </p>
        {backupErr && <p className="text-[13px] text-rose-700 dark:text-rose-300 m-0 mb-3">{backupErr}</p>}
        {backup && (
          <dl className="m-0 grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-3 text-[13px]">
            <div>
              <dt className="text-ink-mut">最近一份</dt>
              <dd className="m-0 mt-0.5 text-ink">
                {backup.latest_name
                  ? `${backup.latest_name} · ${fmtDate(backup.latest_unix)}`
                  : '还没有'}
              </dd>
            </div>
            <div>
              <dt className="text-ink-mut">份数</dt>
              <dd className="m-0 mt-0.5 text-ink">
                {backup.count ?? 0}{backup.keep ? `，保留最近 ${backup.keep} 份` : ''}
                {backup.interval_seconds >= 3600
                  ? `，约每 ${Math.round(backup.interval_seconds / 3600)} 小时一次`
                  : backup.interval_seconds > 0
                    ? `，约每 ${Math.max(1, Math.round(backup.interval_seconds / 60))} 分钟一次`
                    : ''}
              </dd>
            </div>
            <div>
              <dt className="text-ink-mut">上次错误</dt>
              <dd className="m-0 mt-0.5 text-ink">{backup.last_error || '无'}</dd>
            </div>
            <div>
              <dt className="text-ink-mut">订阅密钥</dt>
              <dd className="m-0 mt-0.5 text-ink">{backupKeySource(backup.key_source, backup.key_file)}</dd>
            </div>
          </dl>
        )}
        {backup?.restore && (
          <p className="text-[13px] text-ink-soft m-0 mt-4 leading-relaxed">{backup.restore}</p>
        )}
      </div>
      <div className="border-t border-line-soft pt-8">
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">导出全部数据</h3>
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">
          打一份完整搬家包：用户、节点、规则、流量、订阅口令、落地库、公告、文档、Logo、设置。节点机器不用动。包里有全部凭证，导出必须设置密码加密，密码忘了包就打不开。
        </p>
        <input
          className="input-field w-full max-w-[360px] mb-3 block"
          type="password"
          autoComplete="new-password"
          placeholder="导出密码（至少 8 位）"
          value={migratePass}
          onChange={e => setMigratePass(e.target.value)}
          disabled={busy}
        />
        <button type="button" className="btn-secondary px-4" disabled={busy || migratePass.length < 8} onClick={onExport}>
          {busy ? '处理中…' : '导出全部数据（加密）'}
        </button>
      </div>
      <div className="border-t border-line-soft pt-8">
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">导入并覆盖本机</h3>
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">
          新面板先空装，再把搬家包导进来。会清空本机现有数据，不能和现有账号合并。导入后面板重启；节点 token 不变，域名没换就会自己连回来。
        </p>
        <p className="text-[13px] text-ink-soft m-0 mb-2">在下面打「覆盖本机数据」后再选文件。加密搬家包（.tgz.enc）先填导出时设置的密码；旧版未加密包可留空。</p>
        <input
          className="input-field w-full max-w-[360px] mb-3 block"
          type="password"
          autoComplete="off"
          placeholder="搬家包密码（加密包必填）"
          value={migrateImportPass}
          onChange={e => setMigrateImportPass(e.target.value)}
          disabled={busy}
        />
        <input
          className="input-field w-full max-w-[360px] mb-3"
          type="text"
          autoComplete="off"
          placeholder="覆盖本机数据"
          value={confirmText}
          onChange={e => setConfirmText(e.target.value)}
          disabled={busy}
        />
        <div>
          <button
            type="button"
            className="btn-danger px-4"
            disabled={busy || confirmText.trim() !== '覆盖本机数据'}
            onClick={() => fileRef.current?.click()}
          >
            {busy ? '导入中…' : '选择搬家包并导入'}
          </button>
          <input
            ref={fileRef}
            type="file"
            accept=".tgz,.tar.gz,.enc,application/gzip,application/octet-stream"
            className="hidden"
            onChange={e => onImport(e.target.files?.[0])}
          />
        </div>
        <p className="text-[12px] text-ink-mut mt-3 m-0">
          网站打不开时，SSH 执行 <span className="font-mono">nft-server export -passphrase 密码 -o /root/kids-migrate.tgz</span> 和 <span className="font-mono">nft-server import -passphrase 密码 包.tgz</span>。
        </p>
      </div>
    </div>
  )
}

function CFRecordsPanel({ enabled, zoneName }) {
  const toast = useToast()
  const confirm = useConfirm()
  const [recs, setRecs] = useState(null)
  const [loading, setLoading] = useState(false)
  const [busy, setBusy] = useState(false)
  const [name, setName] = useState('')
  const [ip, setIP] = useState('')

  const load = async () => {
    if (!enabled) { setRecs(null); return }
    setLoading(true)
    try {
      const d = await api.get('/settings/cf-records')
      setRecs(d?.records || [])
    } catch (err) {
      setRecs([])
      toast(err.message, 'error')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => { load() }, [enabled, zoneName]) // eslint-disable-line react-hooks/exhaustive-deps

  const add = async () => {
    const recName = name.trim()
    const content = ip.trim()
    if (!recName || !content) { toast('请填写记录名和 IPv4', 'error'); return }
    setBusy(true)
    try {
      await api.post('/settings/cf-records', { name: recName, content })
      toast('已添加 / 更新 A 记录')
      setName('')
      setIP('')
      await load()
    } catch (err) {
      toast(err.message, 'error')
    } finally {
      setBusy(false)
    }
  }

  const del = async (rec) => {
    if (!(await confirm({ title: '删除 DNS 记录', message: `确认删除 ${rec.name} → ${rec.content}？`, confirmText: '删除', danger: true }))) return
    setBusy(true)
    try {
      await api.del(`/settings/cf-records/${encodeURIComponent(rec.id)}`)
      toast('已删除')
      await load()
    } catch (err) {
      toast(err.message, 'error')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="mt-2 pt-[18px] border-t border-line-soft">
      <div className="flex items-start gap-6">
        <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-2">A 记录</label>
        <div className="flex-1 min-w-0">
          <p className="text-[12px] text-ink-mut m-0 mb-3">在默认 Zone 下添加或删除灰云 A 记录，不用再去 Cloudflare 网站。</p>
          {!enabled ? (
            <p className="text-[13px] text-ink-mut m-0">先保存 Token 和默认 Zone，才能管理记录。</p>
          ) : (
            <>
              <div className="flex items-center gap-2 flex-wrap mb-3">
                <input className="input-field !h-[36px] flex-1 min-w-[160px] font-mono text-[13px]"
                  placeholder="host.example.com" value={name} onChange={e => setName(e.target.value)} />
                <input className="input-field !h-[36px] w-[160px] font-mono text-[13px]"
                  placeholder="1.2.3.4" value={ip} onChange={e => setIP(e.target.value)} />
                <button type="button" className="btn-secondary !h-[36px] px-3" disabled={busy} onClick={add}>添加</button>
                <button type="button" className="btn-secondary !h-[36px] px-3" disabled={loading || busy} onClick={load}>
                  {loading ? '刷新中…' : '刷新'}
                </button>
              </div>
              {loading && recs == null ? (
                <p className="text-[13px] text-ink-mut m-0">加载中…</p>
              ) : !recs || recs.length === 0 ? (
                <p className="text-[13px] text-ink-mut m-0">这个 Zone 还没有 A 记录。</p>
              ) : (
                <div className="overflow-auto max-h-72 rounded-xl border border-line-soft">
                  <table className="tbl">
                    <thead>
                      <tr>
                        <th>名称</th>
                        <th>IP</th>
                        <th style={{ width: 72 }}>TTL</th>
                        <th className="text-right">操作</th>
                      </tr>
                    </thead>
                    <tbody>
                      {recs.map(rec => (
                        <tr key={rec.id || rec.name}>
                          <td className="font-mono text-[12.5px]">{rec.name}</td>
                          <td className="font-mono text-[12.5px]">{rec.content}</td>
                          <td className="text-[12px] text-ink-mut">{rec.ttl === 1 ? 'Auto' : rec.ttl}</td>
                          <td className="text-right">
                            <button type="button" className="link-danger text-xs" disabled={busy || !rec.id} onClick={() => del(rec)}>删除</button>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </>
          )}
        </div>
      </div>
    </div>
  )
}

function compareLoose(a, b) {
  const n = (v) => String(v || '').replace(/^v/i, '').split(/[-+]/)[0]
  return n(a) && n(a) === n(b)
}

function PanelUpdate({ upd, version, busy, err, onCheck, onUpgrade }) {
  const current = upd?.current || version || '—'
  const latest = upd?.latest || ''
  const st = upd?.update || {}
  const running = st.state === 'running'
  const success = st.state === 'success'
  const failed = st.state === 'error'
  const upToDate = !!upd?.up_to_date
  return (
    <div>
      {err && <div className="mb-4 px-3 py-2 bg-transparent border-[1.5px] border-rose-500/40 rounded-xl text-rose-700 dark:text-rose-300 text-sm">{err}</div>}
      <div className="flex items-start gap-6 mb-[22px]">
        <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-1">当前版本</label>
        <div className="flex-1 min-w-0">
          <div className="text-[15px] font-semibold text-ink font-mono">{current}</div>
          <p className="text-[12px] text-ink-mut mt-1.5 m-0">面板本机版本。升级只换本机二进制，不动数据库和节点。没有 systemd 的容器可以直接点升级。若仍提示缺少 nft-upgrade，把发行版里的 nft-upgrade 放到 /usr/local/sbin/ 后再点一次。</p>
        </div>
      </div>
      <div className="flex items-start gap-6 mb-[22px]">
        <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-1">最新版本</label>
        <div className="flex-1 min-w-0">
          <div className="flex items-center gap-2 flex-wrap">
            <span className="text-[15px] font-semibold text-ink font-mono">{latest || (upd ? '未能获取' : '检查中…')}</span>
            {upToDate && <span className="text-[12px] font-semibold text-emerald-700 dark:text-emerald-300">已是最新</span>}
            {!upToDate && latest && !running && <span className="text-[12px] font-semibold text-[color:var(--brand-from)]">可升级</span>}
            {running && <span className="text-[12px] font-semibold text-amber-700 dark:text-amber-300">升级中…</span>}
            {success && st.target && compareLoose(current, st.target) && (
              <span className="text-[12px] font-semibold text-emerald-700 dark:text-emerald-300">已升到 {st.target}</span>
            )}
            {failed && <span className="text-[12px] font-semibold text-rose-700 dark:text-rose-300">上次失败</span>}
          </div>
          {upd?.published_at && (
            <p className="text-[12px] text-ink-mut mt-1.5 m-0">发布于 {String(upd.published_at).replace('T', ' ').replace('Z', ' UTC')}</p>
          )}
          {upd?.html_url && (
            <a href={upd.html_url} target="_blank" rel="noreferrer" className="text-[12px] font-semibold link-accent hover:underline mt-1 inline-block">查看发布说明</a>
          )}
        </div>
      </div>
      {upd?.notes && (
        <div className="flex items-start gap-6 mb-[22px]">
          <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-1">更新说明</label>
          <pre className="flex-1 max-w-[560px] m-0 p-3 rounded-xl bg-raised border border-line-soft text-[12px] text-ink-soft whitespace-pre-wrap break-words max-h-48 overflow-auto">{upd.notes}</pre>
        </div>
      )}
      {(running || st.log || st.error) && (
        <div className="flex items-start gap-6 mb-[22px]">
          <label className="w-[110px] flex-shrink-0 text-[14px] text-ink-soft pt-1">升级日志</label>
          <div className="flex-1 max-w-[560px]">
            {st.error && <p className="text-[13px] text-rose-700 dark:text-rose-300 m-0 mb-2">{st.error}</p>}
            {st.log && (
              <pre className="m-0 p-3 rounded-xl bg-raised border border-line-soft text-[12px] text-ink-soft whitespace-pre-wrap break-words max-h-56 overflow-auto">{st.log}</pre>
            )}
            {running && !st.log && <p className="text-[13px] text-ink-mut m-0">正在下载并替换二进制，面板即将重启…</p>}
          </div>
        </div>
      )}
      <div className="flex items-center gap-3 mt-[8px] flex-wrap">
        <button type="button" className="btn-secondary px-4" disabled={busy || running} onClick={onCheck}>
          {busy && !running ? '检查中…' : '检查更新'}
        </button>
        <button type="button" className="btn-primary px-4" disabled={busy || running || !latest || upToDate} onClick={onUpgrade}>
          {running ? '升级中…' : latest && !upToDate ? `升级到 ${latest}` : '已是最新'}
        </button>
      </div>
    </div>
  )
}
