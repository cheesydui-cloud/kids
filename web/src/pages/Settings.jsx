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
  })
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [logoBusy, setLogoBusy] = useState(false)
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
    setSaving(true)
    try {
      const body = {
        panel_url: form.panel_url,
        panel_name: form.panel_name,
        monitor_url: form.monitor_url,
        alert_webhook_url: form.alert_webhook_url,
        alert_telegram_chat_id: form.alert_telegram_chat_id,
        alert_clear_telegram: !!form.alert_clear_telegram,
        panel_skin: form.panel_skin,
        show_rate_to_user: form.show_rate_to_user,
        traffic_ledger_only: !!form.traffic_ledger_only,
        pool_size: ps,
        panel_lease_hours: leaseH,
        cf_zone_name: form.cf_zone_name,
        cf_ttl: ttl,
        cf_clear_token: !!form.cf_clear_token,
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
    setMigrateBusy(true)
    setError('')
    try {
      const res = await fetch('/api/settings/migrate', { credentials: 'same-origin' })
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
      toast('搬家包已下载，按机密文件保存')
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

function Po0Panel({ form, set, saving, onSave, toast, confirm }) {
  const rows = form.po0_rows || []
  const [busy, setBusy] = useState(false)
  const patch = (key, field, value) => {
    set('po0_rows', rows.map(r => (r.key === key ? { ...r, [field]: value } : r)))
  }
  const remove = (key) => set('po0_rows', rows.filter(r => r.key !== key))
  const hasPinned = rows.some(rowLooksPinned)
  const hasPhone = rows.some(r => r.inModule && (r.keepName || r.token.trim() || r.name.trim()))

  const issue = async (rotate, clashCopy) => {
    if (rotate && !(await confirm({
      title: '更换模块链接',
      message: '旧链接马上失效。手机上已经安装的模块要重新装一次。OpenWrt 和路由器上的定时任务也要换成新命令。',
      confirmText: '更换',
    }))) return
    setBusy(true)
    try {
      if (!(await onSave())) return
      const data = await api.post('/settings/po0-module', { rotate: !!rotate, clash_copy: !!clashCopy })
      return data
    } catch (err) {
      toast(err.message, 'error')
      return null
    } finally {
      setBusy(false)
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
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">加白凭证</h3>
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">一台一行。机器名用来区分，例如广州入口、华东。凭证从这台机器的防火墙卡片复制，每台不一样。家宽钉槽位写在凭证后面，如 pgnfw_…@0。保存后只显示机器名和掩码。</p>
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
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">手机小火箭</h3>
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">勾选「写入手机」的机器会装进模块。模块把官方地址排出代理和隧道，全局路由也会直连这一处。等 10 分钟不会换上这条排除，升级后必须再点一次「安装到小火箭」。不用改模块文字，也不用改底部开关。装完如果没有马上弹出通知，把小火箭开关关一下再打开。链接不要发给别人。</p>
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
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">把直连规则放到 Clash、Mihomo、OpenClash 规则最前面。YAML 的 rules 下写成带横杠的一行。OpenClash 还要打开「绕过本机」，否则路由器自己的加白仍会进代理。Windows、macOS、Android 可以用 po0-clash：打开「po0 加白」，贴上勾选了「写入手机」的凭证，打开自动加白。Android 第一次打开后重启一次 VPN。钉了槽位的家宽不要贴进 po0-clash。</p>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            className="btn-secondary"
            disabled={saving || busy}
            onClick={async () => {
              try {
                await copyToClipboard('IP-CIDR,124.221.69.228/32,DIRECT,no-resolve')
                toast('已复制。放到规则最前面')
              } catch (err) {
                toast(err.message || '复制失败', 'error')
              }
            }}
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
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">OpenWrt</h3>
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">在软路由上整行执行，不要分段贴进 SSH。它会装上每 10 分钟的定时，WAN 重连后几秒再加一次。全部已保存的机器都会加白，钉了槽位的保持钉住。请求直连，不会退出 SSH。改完凭证不用重装，下次运行会向面板要新凭证。同时开着 OpenClash 时，打开「绕过本机」。安装命令不要发给别人。</p>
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
          <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">不是 OpenWrt 时，钉了槽位的机器用这一行。它只加白，不会退出 SSH。要自动跑，把同一行放进 cron，每 10 分钟一次。加白请求直连，不走代理。</p>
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

function MigratePanel({ busy, confirmText, setConfirmText, fileRef, onExport, onImport }) {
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
          面板定时把数据库留在本机 backups 目录。这里只说明怎么恢复，不会在页面里覆盖正在使用的库。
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
          打一份完整搬家包：用户、节点、规则、流量、订阅口令、落地库、公告、文档、Logo、设置。节点机器不用动。包里有密钥，按机密文件保存。
        </p>
        <button type="button" className="btn-secondary px-4" disabled={busy} onClick={onExport}>
          {busy ? '处理中…' : '导出全部数据'}
        </button>
      </div>
      <div className="border-t border-line-soft pt-8">
        <h3 className="text-[15px] font-semibold text-ink m-0 mb-1.5">导入并覆盖本机</h3>
        <p className="text-[13px] text-ink-mut m-0 mb-4 leading-relaxed">
          新面板先空装，再把搬家包导进来。会清空本机现有数据，不能和现有账号合并。导入后面板重启；节点 token 不变，域名没换就会自己连回来。
        </p>
        <p className="text-[13px] text-ink-soft m-0 mb-2">在下面打「覆盖本机数据」后再选文件。</p>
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
            accept=".tgz,.tar.gz,application/gzip"
            className="hidden"
            onChange={e => onImport(e.target.files?.[0])}
          />
        </div>
        <p className="text-[12px] text-ink-mut mt-3 m-0">
          网站打不开时，SSH 执行 <span className="font-mono">nft-server export -o /root/kids-migrate.tgz</span> 和 <span className="font-mono">nft-server import 包.tgz</span>。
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
