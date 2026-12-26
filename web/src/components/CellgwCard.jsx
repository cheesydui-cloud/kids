import { useState, useEffect, useCallback } from 'react'
import { api } from '../lib/api'
import { fmtTime, fmtBytes } from '../lib/fmt'
import { useToast } from './Layout'
import { Badge, Select, Modal, useConfirm } from './ui'

const card = 'bg-surface border border-line rounded-[14px] shadow-[0_1px_2px_rgba(16,24,40,0.04)]'

// Absolute date for a future deadline (cert expiry): fmtTime renders
// relative text, which reads wrong ("刚刚") for dates in the future.
function fmtDate(unixSec) {
  if (!unixSec) return ''
  try { return new Date(unixSec * 1000).toLocaleDateString('zh-CN') } catch { return '' }
}

// Mirrors cellgw.DefaultProfile() on the agent — used only to prefill the
// form for a node that has never been configured.
const PROFILE_DEFAULTS = {
  name: 'default',
  enabled: false,
  domain: '',
  gateway_ip: '',
  client_cidrs: [],
  observe_only: false,
  ads_block: true,
  custom_direct: [],
  custom_proxy: [],
  cn_upstream_doh: 'https://dns.alidns.com/dns-query',
  cn_upstream_doh_backup: 'https://doh.pub/dns-query',
  foreign_upstream: '8.8.8.8:53',
  foreign_upstream_backup: '1.1.1.1:53',
  query_rate_per_sec: 50,
  query_burst: 100,
  max_takeover_conns: 512,
  max_conns_per_source: 64,
  exit_kind: 'direct',
  exit_chain_addr: '',
  exit_node_link: '',
  exit_repo_entry_id: 0,
  exit_repo_entry_name: '',
  cf_zone_id: '',
  cf_zone_name: '',
  cf_record_ip: '',
  cf_record_synced_at: 0,
  cf_record_ip_source: '',
  cf_record_ip_host: '',
  dot_addr: ':853',
  takeover_addr: '0.0.0.0:15001',
  protected_ports: [22],
  cert_file: '',
  key_file: '',
  cert_source: 'manual',
  acme_state: '',
  acme_error: '',
  acme_issued_at: 0,
  acme_cert_not_after: 0,
  acme_fingerprint: '',
  probe_url: 'https://www.gstatic.com/generate_204',
  probe_interval_sec: 60,
  probe_failures: 3,
  assoc_window_sec: 120,
  mem_limit_mb: 256,
}

const EXIT_OPTIONS = [
  { value: 'direct', label: '本机直出' },
  { value: 'chain', label: '中转链（SOCKS5 入口）' },
  { value: 'singbox', label: '节点链接（手贴链接）' },
  { value: 'repo', label: '落地仓库（选现有落地条目）' },
]

const SB_DIST_LABEL = {
  current: '已就绪', installed: '已安装', 'not-installed': '未安装',
  unmanaged: '使用面板指定路径（非分发管理）', 'checksum-mismatch': '校验失败', error: '分发失败',
}

function Switch({ checked, onChange, disabled }) {
  return (
    <button type="button" role="switch" aria-checked={checked} disabled={disabled}
      className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors shrink-0 disabled:opacity-50 ${checked ? 'bg-[color:var(--brand-from)]' : 'bg-gray-500'}`}
      onClick={() => onChange(!checked)}>
      <span className={`inline-block h-4 w-4 transform rounded-full bg-white transition-transform ${checked ? 'translate-x-6' : 'translate-x-1'}`} />
    </button>
  )
}

function Field({ label, hint, children }) {
  return (
    <div>
      <label className="block text-[12.5px] text-ink-soft mb-[7px] font-medium">{label}</label>
      {hint && <p className="mt-[-2px] mb-[7px] text-[11.5px] text-ink-mut leading-snug">{hint}</p>}
      {children}
    </div>
  )
}

const lines = (arr) => (arr || []).join('\n')
const parseLines = (s) => (s || '').split('\n').map(x => x.trim()).filter(Boolean)
// Port lists accept one-per-line or comma/space separated; only
// valid port numbers survive (the server validates again anyway).
const parsePorts = (s) => {
  const out = []
  for (const tok of String(s || '').split(/[\s,，、]+/)) {
    if (!tok) continue
    const n = Number(tok)
    if (Number.isInteger(n) && n >= 1 && n <= 65535 && !out.includes(n)) out.push(n)
  }
  return out
}

// CF 同步时 A 记录值的来源（服务端 resolveCellgwGatewayIP 的口径）。
function cfIPSourceText(source, host) {
  if (source === 'manual') return '手填的网关公网 IP'
  if (source === 'node') return '节点上报 IP'
  if (source === 'resolved') return host ? `由域名 ${host} 解析` : '由节点域名解析'
  return ''
}

// CellgwCard is the node-detail「蜂窝网关」card: config form + live status
// for the per-node cellular gateway (cellgw). Phase 1 is self-use only —
// one "default" profile per node.
export default function CellgwCard({ nodeId }) {
  const toast = useToast()
  const confirm = useConfirm()
  const [view, setView] = useState(null) // { enabled, config, status }
  const [loadErr, setLoadErr] = useState('')
  const [busy, setBusy] = useState(false)
  const [androidOpen, setAndroidOpen] = useState(false)
  const [advOpen, setAdvOpen] = useState(false)
  // 启用前检查 / 首次启用引导 / 启用被拦清单（v0.25.5）
  const [precheck, setPrecheck] = useState(null) // { items, agent_online, checked_at, agent_checked }
  const [precheckBusy, setPrecheckBusy] = useState(false)
  const [guideOpen, setGuideOpen] = useState(false)
  const [blockers, setBlockers] = useState(null) // { items, allowProceed, config }
  const [enableErr, setEnableErr] = useState('')
  const [acmeBusy, setAcmeBusy] = useState(false)

  // Form state (flat; lists kept as newline text).
  const [f, setF] = useState(null)
  const set = (k, v) => setF(prev => ({ ...prev, [k]: v }))

  const applyView = useCallback((v) => {
    setView(v)
    const cfg = v?.config || {}
    const prof = (cfg.profiles && cfg.profiles[0]) || {}
    setF({
      ...PROFILE_DEFAULTS,
      ...prof,
      // A stored repo import reads back as kind=singbox + a repo entry
      // id; the form shows it as the「落地仓库」mode it was saved from.
      exit_kind: prof.exit_kind === 'singbox' && prof.exit_repo_entry_id > 0 ? 'repo' : (prof.exit_kind || 'direct'),
      client_cidrs_text: lines(prof.client_cidrs),
      custom_direct_text: lines(prof.custom_direct),
      custom_proxy_text: lines(prof.custom_proxy),
      // Unset in the stored doc means the agent-side default {22};
      // show exactly that so the operator edits the real set.
      protected_ports_text: lines(((prof.protected_ports === undefined || prof.protected_ports === null) ? [22] : prof.protected_ports).map(String)),
      // Node-level sing-box distribution settings (document fields,
      // not profile fields — buildConfig writes them back to the doc).
      _sb_version: cfg.singbox_version || '',
      _sb_sha256: cfg.singbox_sha256 || '',
      // Keep the rest of the stored document (other profiles, sing-box
      // path…) so a save round-trips it untouched.
      _doc: cfg,
    })
  }, [])

  const load = useCallback(() => {
    api.get(`/nodes/${nodeId}/cellgw`)
      .then(applyView)
      .catch(e => setLoadErr(e?.message || '加载失败'))
  }, [nodeId, applyView])
  useEffect(() => { load() }, [load])

  // While ACME issuance is running, poll so the certificate state
  // flips to 已就绪/失败 without a manual refresh.
  const acmeStateNow = f?.acme_state
  useEffect(() => {
    if (acmeStateNow !== 'issuing') return
    const iv = setInterval(load, 3000)
    return () => clearInterval(iv)
  }, [acmeStateNow, load])

  // ---- 落地仓库出口（快照口径：保存时服务端解析条目为链接） ----
  const [repoExits, setRepoExits] = useState(null)
  useEffect(() => {
    if (!f || f.exit_kind !== 'repo' || repoExits) return
    api.get(`/nodes/${nodeId}/cellgw/repo-exits`)
      .then(d => setRepoExits(d?.entries || []))
      .catch(e => { setRepoExits([]); toast(e.message || '落地仓库条目加载失败', 'error') })
  }, [f?.exit_kind, nodeId]) // eslint-disable-line react-hooks/exhaustive-deps

  const pickRepoExit = (id) => {
    const e = (repoExits || []).find(x => x.id === Number(id))
    if (!e) return
    if (!e.usable) { toast(`该条目不可用作出口：${e.reason || '链接无法转换'}`, 'error'); return }
    setF(prev => ({ ...prev, exit_repo_entry_id: e.id, exit_repo_entry_name: e.name }))
  }

  // ---- Cloudflare 同步（凭据复用落地仓库的 CF 配置） ----
  const [cfOpen, setCfOpen] = useState(false)
  const [cfState, setCfState] = useState(null) // { configured, zones, hint }
  const [cfZoneId, setCfZoneId] = useState('')
  const [cfPrefix, setCfPrefix] = useState('gw')
  const [cfBusy, setCfBusy] = useState(false)

  const openCf = () => {
    setCfOpen(true)
    setCfState(null)
    api.get(`/nodes/${nodeId}/cellgw/cf-zones`)
      .then(d => {
        setCfState(d)
        if (d?.zones?.length) setCfZoneId(d.zones[0].id)
      })
      .catch(e => setCfState({ configured: false, zones: [], hint: e.message || '读取 Cloudflare 域名失败' }))
  }

  const doCfSync = async () => {
    const zone = (cfState?.zones || []).find(z => z.id === cfZoneId)
    if (!zone) { toast('先选择一个域名', 'error'); return }
    setCfBusy(true)
    try {
      const r = await api.post(`/nodes/${nodeId}/cellgw/cf-sync`, { zone_id: zone.id, zone_name: zone.name, prefix: cfPrefix.trim() })
      setF(prev => ({
        ...prev,
        domain: r.domain,
        cf_zone_id: zone.id, cf_zone_name: zone.name,
        cf_record_ip: r.ip, cf_record_synced_at: r.synced_at,
        cf_record_ip_source: r.ip_source || '', cf_record_ip_host: r.ip_host || '',
      }))
      toast(`已同步：${r.domain} → ${r.ip}${r.ip_source_cn ? `（${r.ip_source_cn}）` : ''}（记得保存配置，域名才会下发）`)
      setCfOpen(false)
    } catch (e) {
      toast(e.message || 'Cloudflare 同步失败', 'error')
    } finally { setCfBusy(false) }
  }


  if (loadErr) {
    return (
      <section className={`${card} px-[26px] py-[22px]`}>
        <h2 className="m-0 text-[15px] font-bold">蜂窝网关</h2>
        <div className="mt-3 text-[13px] text-rose-700 dark:text-rose-300">加载失败：{loadErr}</div>
      </section>
    )
  }
  if (!f) {
    return (
      <section className={`${card} px-[26px] py-[22px]`}>
        <h2 className="m-0 text-[15px] font-bold">蜂窝网关</h2>
        <div className="mt-3 text-[13px] text-ink-mut">加载中…</div>
      </section>
    )
  }

  const enabled = !!view?.enabled
  const st = view?.status || null          // db.CellgwStatusRow
  const child = st?.status || {}           // cellgw.Status (+ nft merged by agent)
  const counters = st?.counters || child.counters || {}
  const cert = child.cert || {}
  const acmeCert = view?.acme_cert || null // panel-side issued pair (parsed server-side)
  const certDelivery = child.cert_delivery || null // agent receipt for the delivered pair
  const agentPrecheck = child.precheck || null
  const probe = child.probe || {}
  const nft = child.nft || {}
  // v0.25.9: agent-reported own NIC addresses + the effective gateway
  // IP, for the NAT-shape diagnosis. Old agents never send them —
  // absent means "unknown", render nothing (never guess).
  const localAddrs = Array.isArray(child.local_addrs) && child.local_addrs.length ? child.local_addrs : null
  // v0.25.12: node clock skew (server − agent, seconds), measured by
  // the server when the status arrived. Absent = old agent / no
  // measurement yet — render nothing, never a guessed zero.
  const clockSkew = typeof child.clock_skew_sec === 'number' ? child.clock_skew_sec : null
  const gwIP = child.gateway_ip || f.gateway_ip || ''
  const sbDist = child.singbox_dist || null
  const observed = child.observed_segments || []

  const buildConfig = (enabledFlag, overrides) => {
    const prof = {
      ...PROFILE_DEFAULTS,
      ...Object.fromEntries(Object.entries(f).filter(([k]) => !k.endsWith('_text') && !k.startsWith('_'))),
      enabled: enabledFlag,
      client_cidrs: parseLines(f.client_cidrs_text),
      custom_direct: parseLines(f.custom_direct_text),
      custom_proxy: parseLines(f.custom_proxy_text),
      protected_ports: parsePorts(f.protected_ports_text),
      ...(overrides || {}),
    }
    // 粘贴带进来的首尾空格在前端先去掉（服务端还会再 Normalize 一遍）：
    // 一个前导空格曾经让整次保存被校验拒掉。
    for (const k of ['name', 'domain', 'gateway_ip', 'cn_upstream_doh', 'cn_upstream_doh_backup',
      'foreign_upstream', 'foreign_upstream_backup', 'exit_chain_addr', 'exit_node_link',
      'exit_repo_entry_name', 'dot_addr', 'takeover_addr', 'cert_file', 'key_file', 'probe_url']) {
      if (typeof prof[k] === 'string') prof[k] = prof[k].trim()
    }
    //「落地仓库」is an input mode, and the payload must say so: the
    // server resolves exit_kind='repo' + entry id into a sing-box
    // snapshot BEFORE validation. Rewriting the kind to 'singbox'
    // here (v0.25.2's bug) skipped that resolution entirely, and
    // validation then rejected the save for an empty pasted link the
    // operator never had. Send 'repo' verbatim; the server fills in
    // the snapshot link.
    if (f.exit_kind === 'repo') {
      prof.exit_kind = 'repo'
      prof.exit_node_link = ''
    } else {
      prof.exit_repo_entry_id = 0
      prof.exit_repo_entry_name = ''
      if (f.exit_kind !== 'singbox') prof.exit_node_link = prof.exit_node_link || ''
    }
    const doc = { ...(f._doc || {}) }
    doc.singbox_version = (f._sb_version || '').trim()
    doc.singbox_sha256 = (f._sb_sha256 || '').trim()
    const profiles = [...(doc.profiles || [])]
    if (profiles.length) profiles[0] = prof
    else profiles.push(prof)
    doc.profiles = profiles
    return doc
  }

  const save = async (enabledFlag, prebuilt) => {
    setBusy(true)
    try {
      await api.post(`/nodes/${nodeId}/cellgw`, { enabled: enabledFlag, config: prebuilt || buildConfig(enabledFlag) })
      toast(enabledFlag ? '蜂窝网关已保存并启用' : '蜂窝网关配置已保存')
      setEnableErr('')
      load()
      return true
    } catch (e) {
      if (enabledFlag) setEnableErr(e.message || '启用失败')
      toast(e.message || '保存失败', 'error')
      return false
    } finally { setBusy(false) }
  }

  // ---- 启用前检查 ----
  const runPrecheck = async (config) => {
    setPrecheckBusy(true)
    try {
      const r = await api.post(`/nodes/${nodeId}/cellgw/precheck`, { config: config || buildConfig(false) })
      setPrecheck(r)
      // Node-side items (ports/cert files/exit) arrive with the
      // agent's next status report; re-ask a few times until they land.
      let tries = 0
      const iv = setInterval(async () => {
        tries += 1
        try {
          const r2 = await api.post(`/nodes/${nodeId}/cellgw/precheck`, { config: config || buildConfig(false) })
          setPrecheck(r2)
          const pending = (r2?.items || []).some(it => it.ok === null || it.ok === undefined)
          if (!pending || tries >= 4) clearInterval(iv)
        } catch { clearInterval(iv) }
      }, 3000)
      return r
    } catch (e) {
      toast(e.message || '启用前检查失败', 'error')
      return null
    } finally { setPrecheckBusy(false) }
  }

  // ---- ACME 签发 ----
  const issueACME = async () => {
    setAcmeBusy(true)
    try {
      // Issuance keys off the SAVED profile: persist the current form
      // first (saving never requires a cert since v0.25.5).
      const okSave = await save(enabled)
      if (!okSave) return
      const r = await api.post(`/nodes/${nodeId}/cellgw/acme-issue`, {})
      toast(r?.state === 'issuing' ? '已开始签发，状态会自动刷新' : '签发已触发')
      load()
    } catch (e) {
      toast(e.message || '签发失败', 'error')
    } finally { setAcmeBusy(false) }
  }

  // ---- 启用网关（带引导与逐项拦截说明） ----
  const HARD_KEYS = ['agent_version', 'cert', 'whitelist', 'ports']
  const enableGateway = async () => {
    setEnableErr('')
    // 首次启用引导：白名单为空且观察模式关 → 先讲清观察模式这条路，
    // 不要用一个「必填」把人堵死。
    if (parseLines(f.client_cidrs_text).length === 0 && !f.observe_only) {
      setGuideOpen(true)
      return
    }
    await proceedEnable(null)
  }
  const proceedEnable = async (overrides) => {
    const cfg = buildConfig(true, overrides)
    const r = await runPrecheck(cfg)
    const items = r?.items || []
    const hard = items.filter(it => it.ok === false && HARD_KEYS.includes(it.key))
    const soft = items.filter(it => it.ok === false && !HARD_KEYS.includes(it.key))
    if (hard.length) {
      setBlockers({ items: [...hard, ...soft], allowProceed: false, config: cfg })
      return
    }
    if (soft.length) {
      setBlockers({ items: soft, allowProceed: true, config: cfg })
      return
    }
    await save(true, cfg)
  }

  const disable = async () => {
    if (!(await confirm({
      title: '停用蜂窝网关',
      message: '停用后节点上的网关子进程会停止、nftables 网关表会被删除，手机蜂窝分流立即失效（配置保留，可随时重新启用）。',
      confirmText: '停用', danger: true,
    }))) return
    setBusy(true)
    try {
      await api.post(`/nodes/${nodeId}/cellgw`, { enabled: false, config: buildConfig(false) })
      toast('蜂窝网关已停用')
      load()
    } catch (e) {
      toast(e.message || '停用失败', 'error')
    } finally { setBusy(false) }
  }

  // 出口探活回退直出后唯一的恢复路径：手动切回所选出口（不自动切回，
  // 防节点抖动时来回跳）。服务端下发 cellgw_restore 帧到节点执行。
  const restoreExit = async () => {
    setBusy(true)
    try {
      await api.post(`/nodes/${nodeId}/cellgw/restore-exit`, {})
      toast('已下发恢复指令，稍后刷新状态确认实际出口')
      setTimeout(load, 1500)
    } catch (e) {
      toast(e.message || '恢复出口失败', 'error')
    } finally { setBusy(false) }
  }

  const downloadProfile = async (variant) => {
    try {
      const d = await api.post(`/nodes/${nodeId}/cellgw/profile-token`, { variant })
      if (d?.path) window.open(d.path, '_blank')
      else toast('未拿到下载路径', 'error')
    } catch (e) { toast(e.message || '生成下载链接失败', 'error') }
  }

  const addObserved = (seg) => {
    const cur = parseLines(f.client_cidrs_text)
    if (cur.includes(seg)) { toast(`${seg} 已在白名单里`); return }
    set('client_cidrs_text', [...cur, seg].join('\n'))
    toast(`已加入白名单（未保存）：${seg}`)
  }
  const addAllObserved = () => {
    const cur = parseLines(f.client_cidrs_text)
    const add = observed.filter(s => !cur.includes(s))
    if (!add.length) { toast('没有新的来源段可加入'); return }
    set('client_cidrs_text', [...cur, ...add].join('\n'))
    toast(`已加入 ${add.length} 个来源段（未保存）`)
  }

  return (
    <section className={`${card} px-[26px] py-[22px]`}>
      <div className="flex items-center gap-2.5 flex-wrap mb-1.5">
        <h2 className="m-0 text-[15px] font-bold">蜂窝网关</h2>
        {enabled
          ? (st?.running
            ? <Badge color="green">运行中</Badge>
            : <Badge color="amber">已启用 · 未运行</Badge>)
          : <Badge color="gray">未启用</Badge>}
        {probe.fell_back && <Badge color="red">出口已回退直出</Badge>}
        <span className="flex-1" />
        {probe.fell_back && (
          <button onClick={restoreExit} disabled={busy} className="btn-primary text-xs">恢复所选出口</button>
        )}
        <button onClick={load} className="btn-secondary text-xs">刷新状态</button>
        {enabled
          ? <button onClick={disable} disabled={busy} className="btn-danger text-xs">停用网关</button>
          : <button onClick={enableGateway} disabled={busy} className="btn-primary text-xs px-4">{busy ? '处理中…' : '启用网关'}</button>}
      </div>
      <p className="m-0 mb-4 text-[12.5px] text-ink-mut">
        自用功能：手机装描述文件后，蜂窝数据自动分流（国内直连、国外走所选出口、广告 DNS 拦截）。配置改完点「保存配置」才会下发到节点。
      </p>
      {view && view.agent_ok === false && (
        <div className="mb-3 px-3 py-2 border-[1.5px] border-amber-500/45 rounded-xl text-[12.5px] text-amber-800 dark:text-amber-300">
          节点 Agent 版本过低或未上报版本{view.agent_version ? `（当前 ${view.agent_version}）` : ''}：低于 v0.25.0 的 Agent 不认识网关配置，启用会被直接拒绝（不会假装生效）。请先升级该节点 Agent 再启用蜂窝网关。
        </div>
      )}

      {/* ---- 状态区 ---- */}
      {st && (
        <div className="mb-4 grid grid-cols-2 md:grid-cols-4 gap-x-5 gap-y-2 text-[12.5px]">
          <div><span className="text-ink-mut">子进程</span><br />{st.running ? '运行中' : '未运行'} · 重启 {st.restarts || 0} 次</div>
          <div><span className="text-ink-mut">规则集版本</span><br /><span className="font-mono">{child.ruleset_version || '—'}</span></div>
          <div><span className="text-ink-mut">nftables 表</span><br />{nft.applied ? '已应用' : (enabled ? '未应用' : '—')}</div>
          <div><span className="text-ink-mut">状态更新</span><br />{fmtTime(st.updated_at)}</div>
          <div><span className="text-ink-mut">证书</span><br />
            {f.cert_source === 'acme'
              ? (acmeCert
                ? <>自动签发 · 到期 {fmtDate(acmeCert.not_after)}（剩 {acmeCert.days_left} 天）{acmeCert.days_left <= 30 ? ' · 将自动续期' : ''}
                    {certDelivery
                      ? (certDelivery.ok
                        ? (acmeCert.fingerprint && certDelivery.fingerprint === acmeCert.fingerprint
                          ? ' · 已下发到节点 ✓'
                          : ' · 节点已收到（指纹对不上，可能在等新证书生效）')
                        : ` · 下发失败：${certDelivery.error || '未知'}`)
                      : ' · 等待下发到节点'}
                  </>
                : (f.acme_state === 'issuing'
                  ? '自动签发中…'
                  : f.acme_state === 'failed'
                    ? `自动签发失败：${f.acme_error || '见证书区'}`
                    : '自动签发 · 还没签发（在下方证书区点「立即签发」）'))
              : (cert.present
                ? <>手工证书 · 到期 {fmtDate(cert.not_after)}（剩 {cert.days_left} 天）{cert.days_left <= 7 ? ' ⚠️' : ''}</>
                : '手工证书 · 节点上未加载到证书文件')}
          </div>
          <div><span className="text-ink-mut">出口探活</span><br />
            {probe.configured_kind
              ? <>配置 {probe.configured_kind} · 实际 {probe.active_kind}{probe.fell_back ? ` · ${fmtTime(probe.fell_back_at)} 回退` : ''}</>
              : '—'}
            {probe.last_error && (
              <><br /><span className="text-rose-700 dark:text-rose-300">最近探活失败{probe.probe_url ? `（目标 ${probe.probe_url}）` : ''}：{probe.last_error}</span></>
            )}
            {probe.last_error && clockSkew !== null && Math.abs(clockSkew) > 120 && (
              <><br /><span className="text-amber-800 dark:text-amber-300">另注意：节点时钟偏差约 {Math.abs(clockSkew)} 秒（超过 120 秒）。REALITY 握手带时间戳，时钟不准是 vless 握手被落地关断（sing-box 日志里的 EOF）的头号嫌疑——请先给节点开启 NTP 校时，再看出口。</span></>
            )}
          </div>
          <div><span className="text-ink-mut">出口路径</span><br />
            {child.exit_mode === 'singbox'
              ? <>sing-box 全协议{child.exit_protocol ? `（${child.exit_protocol}）` : ''}{child.singbox_version ? ` · v${child.singbox_version}` : ''}</>
              : child.exit_mode === 'native'
                ? <span className="text-amber-800 dark:text-amber-300">原生兼容模式（仅 ss/socks）</span>
                : '—'}
          </div>
          <div><span className="text-ink-mut">sing-box 分发</span><br />
            {sbDist
              ? <>{SB_DIST_LABEL[sbDist.state] || sbDist.state}
                  {sbDist.installed_version ? ` · 已装 v${sbDist.installed_version}` : ''}
                  {sbDist.want_version && sbDist.want_version !== sbDist.installed_version ? ` · 目标 v${sbDist.want_version}` : ''}</>
              : '—'}
            {child.singbox === 'running' && (
              <><br />{child.singbox_running
                ? <span className="text-emerald-700 dark:text-emerald-300">进程存活</span>
                : <span className="text-rose-700 dark:text-rose-300">进程不在（已退出）</span>}
                {(child.singbox_restarts || 0) > 0 ? ` · 已重启 ${child.singbox_restarts} 次` : ''}</>
            )}
            {Array.isArray(child.singbox_log_tail) && child.singbox_log_tail.length > 0 && (
              <details className="mt-1.5">
                <summary className="cursor-pointer text-[12.5px] text-ink-mut select-none">sing-box 日志（最近 {child.singbox_log_tail.length} 行）</summary>
                <ul className="mt-1.5 mb-1 pl-0 list-none space-y-0.5">
                  {child.singbox_log_tail.map((line, i) => (
                    <li key={i} className="font-mono text-[11.5px] leading-snug break-all text-ink-mut">{line}</li>
                  ))}
                </ul>
              </details>
            )}
          </div>
          <div className="col-span-2"><span className="text-ink-mut">计数（子进程本次运行累计）</span><br />
            到达查询 {counters.queries ?? 0} · 已答 {counters.delivered ?? 0} · 直连答 {counters.direct_answers ?? 0} · 兜底直答 {counters.direct_fallback ?? 0} · 网关答 {counters.gateway_answers ?? 0} · 广告拦截 {counters.ads_blocked ?? 0} · 拒绝 {counters.refused ?? 0} · 限速 {counters.rate_limited ?? 0} · 接管到达 {counters.takeover_arrived ?? 0} · 接管成功 {counters.takeover_conns ?? 0} · 白名单拒绝 {counters.takeover_refused_source ?? 0} · 无目标拒绝 {counters.takeover_no_target ?? 0} · 拨号失败 {counters.takeover_dial_failures ?? 0} · 上限拒绝 {counters.takeover_refused_limit ?? 0} · 接管流量 {fmtBytes(counters.takeover_bytes || 0)} · DoT 连接 {counters.dot_conns ?? 0} · TLS 握手失败 {counters.dot_handshake_failures ?? 0}
            {counters.takeover_last_source_error && (
              <><br /><span className="text-rose-700 dark:text-rose-300">最近接管失败（白名单）：{counters.takeover_last_source_error}</span></>
            )}
            {counters.takeover_last_no_target_error && (
              <><br /><span className="text-rose-700 dark:text-rose-300">最近接管失败（无目标）：{counters.takeover_last_no_target_error}</span></>
            )}
            {counters.takeover_last_dial_error && (
              <><br /><span className="text-rose-700 dark:text-rose-300">最近接管失败（拨号）：{counters.takeover_last_dial_error}</span></>
            )}
            {counters.takeover_last_limit_error && (
              <><br /><span className="text-rose-700 dark:text-rose-300">最近接管失败（连接上限）：{counters.takeover_last_limit_error}</span></>
            )}
            {counters.dot_handshake_last_error && (
              <><br /><span className="text-rose-700 dark:text-rose-300">最近一次 TLS 握手失败：{counters.dot_handshake_last_error}</span></>
            )}
          </div>
          {localAddrs && (
            <div className="col-span-2"><span className="text-ink-mut">本机网卡</span><br /><span className="font-mono">{localAddrs.join(', ')}</span></div>
          )}
          {clockSkew !== null && (
            <div className="col-span-2"><span className="text-ink-mut">节点时钟偏差</span><br />
              约 {Math.abs(clockSkew)} 秒{Math.abs(clockSkew) > 120
                ? <span className="text-amber-800 dark:text-amber-300">（偏大：会影响 REALITY 类握手，请给节点开启 NTP 校时）</span>
                : ''}
            </div>
          )}
        </div>
      )}
      {Array.isArray(child.events) && child.events.length > 0 && (
        <details className="mb-4 border border-line rounded-xl px-4 py-2.5">
          <summary className="cursor-pointer text-[12.5px] text-ink-mut select-none">最近事件（子进程保留最近 {child.events.length} 条：拒绝 / 拨号失败 / 探活回退）</summary>
          <ul className="mt-2 mb-1 pl-0 list-none space-y-1">
            {[...child.events].reverse().map((ev, i) => (
              <li key={i} className="text-[12.5px] leading-relaxed break-all">
                <span className="text-ink-mut font-mono">{fmtTime(ev.ts)}</span>{' '}
                <span className="text-rose-700 dark:text-rose-300">{ev.text}</span>
              </li>
            ))}
          </ul>
        </details>
      )}
      {localAddrs && gwIP && !localAddrs.includes(gwIP) && (
        <div className="mb-3 px-3 py-2 border-[1.5px] border-amber-500/45 rounded-xl text-[12.5px] text-amber-800 dark:text-amber-300">
          本机为 NAT 形态（公网 IP 不在网卡上），接管按本地地址匹配——这是 1:1 NAT 节点的正常形态，国外流量照常接管，不用处理。
        </div>
      )}
      {sbDist?.error && (
        <div className="mb-3 px-3 py-2 border-[1.5px] border-rose-500/40 rounded-xl text-[12.5px] text-rose-700 dark:text-rose-300 break-all">
          sing-box 分发未成功：{sbDist.error}（已装版本照常运行，不会冒充新版本）
        </div>
      )}
      {child.singbox_error && (child.singbox_restarts || 0) > 0 && (
        <div className="mb-3 px-3 py-2 border-[1.5px] border-rose-500/40 rounded-xl text-[12.5px] text-rose-700 dark:text-rose-300 break-all">
          sing-box 最近一次退出：{child.singbox_error}（已自动重启 {child.singbox_restarts} 次；出口探活若持续失败回退，多半就是它没活稳）
          {Array.isArray(child.singbox_last_exit_tail) && child.singbox_last_exit_tail.length > 0 && (
            <>
              <div className="mt-1.5">退出前最后 {child.singbox_last_exit_tail.length} 行（单独留存，不会被重启后的新日志冲掉）：</div>
              <ul className="mt-1 mb-0.5 pl-0 list-none space-y-0.5">
                {child.singbox_last_exit_tail.map((line, i) => (
                  <li key={i} className="font-mono text-[11.5px] leading-snug">{line}</li>
                ))}
              </ul>
            </>
          )}
        </div>
      )}
      {nft.error && (
        <div className="mb-3 px-3 py-2 border-[1.5px] border-rose-500/40 rounded-xl text-[12.5px] text-rose-700 dark:text-rose-300 break-all">
          nftables 应用失败：{nft.error}
        </div>
      )}
      {(nft.warnings || []).map((w, i) => (
        <div key={i} className="mb-3 px-3 py-2 border-[1.5px] border-amber-500/45 rounded-xl text-[12.5px] text-amber-800 dark:text-amber-300 break-all">
          规则提示（端口 {w.Port}）：{w.Reason}
        </div>
      ))}
      {st?.last_error && (
        <div className="mb-3 px-3 py-2 border-[1.5px] border-rose-500/40 rounded-xl text-[12.5px] text-rose-700 dark:text-rose-300 break-all">
          子进程最近错误：{st.last_error}
        </div>
      )}

      {/* ---- 启用前检查 ---- */}
      <div className="mb-4 border border-line rounded-xl px-4 py-3">
        <div className="flex items-center gap-2.5 flex-wrap">
          <span className="text-[13px] font-semibold">启用前检查</span>
          <span className="text-[12px] text-ink-mut">启用前把整条路一次查完：哪项不过、为什么、去哪补，都写在下面。</span>
          <span className="flex-1" />
          <button onClick={() => runPrecheck()} disabled={precheckBusy} className="btn-secondary text-xs">
            {precheckBusy ? '检查中…' : precheck ? '重新检查' : '开始检查'}
          </button>
        </div>
        {precheck && (
          <ul className="mt-2.5 mb-0 pl-0 list-none space-y-1.5">
            {precheck.items.map(it => (
              <li key={it.key} className="flex gap-2 text-[12.5px] leading-relaxed">
                <span className={it.ok === true ? 'text-emerald-600' : it.ok === false ? 'text-rose-600' : 'text-ink-mut'}>
                  {it.ok === true ? '✓' : it.ok === false ? '✗' : '…'}
                </span>
                <span>
                  <span className="font-medium">{it.label}</span>
                  <span className="text-ink-soft">：{it.detail}</span>
                  {it.ok === false && it.fix && <span className="block text-ink-mut">怎么补：{it.fix}</span>}
                </span>
              </li>
            ))}
          </ul>
        )}
        {precheck && !precheck.agent_online && (
          <p className="mt-2 mb-0 text-[12px] text-amber-800 dark:text-amber-300">节点当前不在线：端口、证书文件、出口这三项是节点侧检查，要等节点上线后再点「重新检查」。</p>
        )}
      </div>
      {enableErr && (
        <div className="mb-3 px-3 py-2 border-[1.5px] border-rose-500/40 rounded-xl text-[12.5px] text-rose-700 dark:text-rose-300 break-all whitespace-pre-line">
          启用没成功：{enableErr}
        </div>
      )}

      {/* ---- 已知边界（如实文案） ---- */}
      <div className="mb-4 px-3 py-2 bg-transparent border-[1.5px] border-amber-500/45 rounded-xl text-amber-800 dark:text-amber-300 text-[12.5px] leading-relaxed">
        已知边界：蜂窝版描述文件仅在蜂窝数据下生效，连接 Wi-Fi 时自动停用；数据面仅 IPv4；无 SNI 且无法靠查询记录关联的少数 App 可能不兼容；直接连接 IP 的 App 不经过网关；UDP 应用（游戏、语音）不走网关。网关域名必须有指向本节点的公共 DNS A 记录，否则描述文件装上也连不上。另有「蜂窝+WiFi」全网版描述文件：Wi-Fi 下同样走网关分流，但酒店、机场等需登录页的公共 Wi-Fi 装这份会弹不出登录页，少数封 853 端口的 Wi-Fi 会断解析，只建议在自己的 Wi-Fi 使用。
        <br />白名单的真实粒度（请知悉）：白名单只能锁到运营商 NAT 网段这一层，没法精确到你一个人——同段陌生人只要知道网关域名（它写在 DoT 证书里，可经证书公开日志查到），仍可能蹭用你的解析和出口流量。自用可接受，但请把 CIDR 收到尽量小的段。另外，无 SNI 连接靠「近期查询记录」猜目标：蜂窝出口 IP 是多人共享的 NAT 地址，极小概率会把别人的查询误关联到你的连接上（多义时一律拒绝，宁可断开不乱连），表现为个别 App 偶发连不上，重开即可。
      </div>

      {/* ---- 配置表单 ---- */}
      <div className="grid grid-cols-1 md:grid-cols-2 gap-x-6 gap-y-4">
        <Field label="网关域名" hint="如 gw.example.com；其公共 A 记录必须指向本节点">
          <div className="flex gap-2">
            <input className="input-field font-mono w-full" value={f.domain} onChange={e => set('domain', e.target.value)} placeholder="gw.example.com" />
            <button type="button" onClick={openCf} className="btn-secondary text-xs whitespace-nowrap px-3">从 Cloudflare 选择</button>
          </div>
          {f.cf_record_ip && (
            <p className="mt-1.5 mb-0 text-[12px] text-ink-mut">
              CF 已同步：A 记录 → <span className="font-mono">{f.cf_record_ip}</span>{cfIPSourceText(f.cf_record_ip_source, f.cf_record_ip_host) ? ` · 来源：${cfIPSourceText(f.cf_record_ip_source, f.cf_record_ip_host)}` : ''}{f.cf_record_synced_at ? ` · ${fmtTime(f.cf_record_synced_at)}` : ''}{f.cf_zone_name ? `（${f.cf_zone_name}）` : ''}
            </p>
          )}
        </Field>
        <Field label="网关公网 IP" hint="国外域名回答给手机的地址；留空用节点对外地址">
          <input className="input-field font-mono w-full" value={f.gateway_ip} onChange={e => set('gateway_ip', e.target.value)} placeholder="留空自动" />
        </Field>
        <Field label="出口">
          <Select value={f.exit_kind} onChange={v => set('exit_kind', v)} options={EXIT_OPTIONS} />
        </Field>
        {f.exit_kind === 'chain' && (
          <Field label="中转链 SOCKS5 入口" hint="链首的 SOCKS5 地址，如 127.0.0.1:11080">
            <input className="input-field font-mono w-full" value={f.exit_chain_addr} onChange={e => set('exit_chain_addr', e.target.value)} placeholder="host:port" />
          </Field>
        )}
        {f.exit_kind === 'singbox' && (
          <Field label="节点分享链接" hint={view?.exit_link_set && !f.exit_node_link ? '已配置（出于安全不回显）：留空保存 = 保持不变；粘贴新链接 = 替换。协议支持同前：ss / vmess / vless（含 REALITY）/ trojan / hysteria2 / tuic / socks' : '支持 ss / vmess / vless（含 REALITY）/ trojan / hysteria2 / tuic / socks，经节点上的 sing-box 出站（全协议）；sing-box 不可用时 ss/socks 走原生兼容模式，其他协议会明确报错，不会假装生效'}>
            <input className="input-field font-mono w-full" value={f.exit_node_link} onChange={e => set('exit_node_link', e.target.value)} placeholder="ss://…" />
          </Field>
        )}
        {f.exit_kind === 'repo' && (
          <Field label="落地仓库条目" hint="保存时服务端把条目解析成节点链接快照下发，与手贴链接走同一条出口路径">
            {repoExits === null
              ? <div className="text-[12.5px] text-ink-mut py-2">加载落地仓库条目中…</div>
              : repoExits.length === 0
                ? <div className="text-[12.5px] text-amber-800 dark:text-amber-300 py-2">落地仓库里还没有条目：先去「落地仓库」添加落地节点，再回来选。</div>
                : <Select
                    value={f.exit_repo_entry_id || ''}
                    onChange={pickRepoExit}
                    placeholder="选择一个落地条目"
                    options={repoExits.map(e => ({
                      value: e.id,
                      label: `${e.name} — ${e.host}:${e.port}${e.usable ? '' : `（不可用：${e.reason || '链接无法转换'}）`}`,
                    }))}
                  />}
            <p className="mt-1.5 mb-0 text-[12px] leading-relaxed text-amber-800 dark:text-amber-300">
              快照口径：条目内容变更后，需重新保存一次本配置才生效（不会实时同步）。
            </p>
          </Field>
        )}
        <Field label="国内上游 DoH（带 ECS）" hint="主上游故障时自动切备用上游，单次查询不再卡 5 秒以上">
          <input className="input-field font-mono w-full" value={f.cn_upstream_doh} onChange={e => set('cn_upstream_doh', e.target.value)} />
        </Field>
        <Field label="国外上游 DNS" hint="host:port，用于学国外域名真实地址与 geoip 兜底判定；主上游故障自动切备用">
          <input className="input-field font-mono w-full" value={f.foreign_upstream} onChange={e => set('foreign_upstream', e.target.value)} />
        </Field>
        <div className="flex items-center justify-between gap-3">
          <div className="text-[13px] text-ink-soft">广告拦截（DNS 层 NXDOMAIN）</div>
          <Switch checked={!!f.ads_block} onChange={v => set('ads_block', v)} />
        </div>
        <div>
          <div className="flex items-center justify-between gap-3">
            <div className="text-[13px] text-ink-soft">观察模式（不拦白名单外来源，只记录来源段）</div>
            <Switch checked={!!f.observe_only} onChange={v => set('observe_only', v)} />
          </div>
          {f.observe_only && (
            <p className="mt-1.5 mb-0 text-[12px] leading-relaxed text-amber-800 dark:text-amber-300">
              ⚠ 观察模式期间网关对全网开放：任何人都能用你的解析与出口。它只用于头几天收集自己的来源段，收集完请立刻关掉观察模式并把白名单收紧。开启满 24 小时节点会自动关闭观察模式{child.observe_auto_off_unix ? `（预计 ${fmtTime(child.observe_auto_off_unix)}）` : ''}。
            </p>
          )}
          {child.observe_auto_disabled && !f.observe_only && (
            <p className="mt-1.5 mb-0 text-[12px] leading-relaxed text-amber-800 dark:text-amber-300">
              观察模式已在开启满 24 小时后被节点自动关闭，现按白名单拦截白名单外来源。
            </p>
          )}
        </div>
        <Field label="自定义直连域名（一行一个，后缀匹配）">
          <textarea className="input-field font-mono w-full" rows={3} value={f.custom_direct_text} onChange={e => set('custom_direct_text', e.target.value)} placeholder={'example.cn'} />
        </Field>
        <Field label="自定义代理域名（一行一个，后缀匹配）">
          <textarea className="input-field font-mono w-full" rows={3} value={f.custom_proxy_text} onChange={e => set('custom_proxy_text', e.target.value)} placeholder={'example.com'} />
        </Field>
        <div className="md:col-span-2">
          <Field label="来源白名单 CIDR（一行一个；启用且非观察模式时必填，空 = 谁都用不了）">
            <textarea id="cellgw-whitelist" className="input-field font-mono w-full" rows={3} value={f.client_cidrs_text} onChange={e => set('client_cidrs_text', e.target.value)} placeholder={'203.0.113.0/24'} />
          </Field>
          {observed.length > 0 && (
            <div className="mt-2 flex items-center gap-2 flex-wrap text-[12.5px]">
              <span className="text-ink-mut">近期来源段：</span>
              {observed.map(seg => (
                <span key={seg} className="inline-flex items-center gap-1.5 font-mono border border-line rounded-full pl-2.5 pr-1 py-[2px]">
                  {seg}
                  <button type="button" onClick={() => addObserved(seg)} className="btn-secondary !h-6 px-2 text-[11px]">加入</button>
                </span>
              ))}
              <button type="button" onClick={addAllObserved} className="btn-secondary !h-6 px-2 text-[11px]">全部加入</button>
            </div>
          )}
        </div>
      </div>

      <button type="button" onClick={() => setAdvOpen(!advOpen)} className="mt-4 text-[12.5px] link-accent cursor-pointer bg-transparent border-0 p-0">
        {advOpen ? '收起高级设置' : '高级设置（证书 / 监听 / 探活 / 上游 / 限速）'}
      </button>
      {advOpen && (
        <div className="mt-3 grid grid-cols-1 md:grid-cols-2 gap-x-6 gap-y-4">
          <div className="md:col-span-2">
            <label className="block text-[12.5px] text-ink-soft mb-[7px] font-medium">证书来源</label>
            <div className="flex gap-2 flex-wrap">
              <button type="button" onClick={() => set('cert_source', 'acme')}
                className={`btn-secondary text-xs px-3 ${f.cert_source === 'acme' ? '!border-[color:var(--brand-from)] font-semibold' : ''}`}>
                自动签发（Let's Encrypt · Cloudflare DNS 验证）
              </button>
              <button type="button" onClick={() => set('cert_source', 'manual')}
                className={`btn-secondary text-xs px-3 ${f.cert_source !== 'acme' ? '!border-[color:var(--brand-from)] font-semibold' : ''}`}>
                手工放文件（自己把证书放到节点上）
              </button>
            </div>
            {f.cert_source === 'acme' ? (
              <div className="mt-2.5 border border-line rounded-xl px-3.5 py-3 text-[12.5px] leading-relaxed">
                <div>
                  状态：
                  {f.acme_state === 'ready' && acmeCert
                    ? <>已就绪 · 到期 {fmtDate(acmeCert.not_after)}（剩 {acmeCert.days_left} 天，到期前 30 天自动续期）</>
                    : f.acme_state === 'issuing'
                      ? '签发中…（状态会自动刷新）'
                      : f.acme_state === 'failed'
                        ? '上次签发失败'
                        : '还没签发'}
                  {acmeCert?.fingerprint && <span className="block text-ink-mut font-mono text-[11.5px]">指纹 {acmeCert.fingerprint.slice(0, 16)}…{certDelivery?.fingerprint === acmeCert.fingerprint ? ' · 节点回执一致 ✓' : ''}</span>}
                </div>
                {f.acme_state === 'failed' && f.acme_error && (
                  <div className="mt-1.5 text-rose-700 dark:text-rose-300 break-all">失败原因：{f.acme_error}</div>
                )}
                <p className="mt-1.5 mb-2 text-ink-mut">
                  用落地仓库同一份 Cloudflare 凭据给「网关域名」签证书（DNS 验证）；证书存在面板里、经节点的安全连接下发到节点，私钥不会出现在浏览器里。改域名后会自动重签。
                </p>
                <button type="button" onClick={issueACME} disabled={acmeBusy || busy} className="btn-primary text-xs px-4">
                  {acmeBusy ? '处理中…' : f.acme_state === 'ready' ? '重新签发' : '立即签发'}
                </button>
              </div>
            ) : (
              <p className="mt-2 mb-0 text-[12px] text-ink-mut leading-relaxed">手工模式：把证书和私钥文件放到节点上，填下面的路径；子进程会自动热加载新文件。保存配置不要求证书先就位，启用时才会检查。</p>
            )}
          </div>
          {f.cert_source !== 'acme' && (
            <>
              <Field label="证书文件路径（节点本地）">
                <input className="input-field font-mono w-full" value={f.cert_file} onChange={e => set('cert_file', e.target.value)} placeholder="/etc/nft-agent/cellgw/cert.pem" />
              </Field>
              <Field label="私钥文件路径（节点本地）">
                <input className="input-field font-mono w-full" value={f.key_file} onChange={e => set('key_file', e.target.value)} placeholder="/etc/nft-agent/cellgw/key.pem" />
              </Field>
            </>
          )}
          <Field label="DoT 监听地址">
            <input className="input-field font-mono w-full" value={f.dot_addr} onChange={e => set('dot_addr', e.target.value)} />
          </Field>
          <Field label="接管监听地址（nftables REDIRECT 落点）" hint="必须保持通配 0.0.0.0：REDIRECT 把目标改写成入接口的地址（如节点公网 IP），不是 127.0.0.1，绑回环永远收不到接管连接。外网直打接管口由 nftables 的 ct mark 规则 drop、代理自身再复查来源白名单，不构成开放代理">
            <input className="input-field font-mono w-full" value={f.takeover_addr} onChange={e => set('takeover_addr', e.target.value)} />
          </Field>
          {(() => {
            const host = String(f.takeover_addr || '').replace(/:\d+$/, '').replace(/^\[|\]$/g, '')
            return host === '127.0.0.1' || host === '::1' || host === 'localhost' ? (
              <p className="mt-[-6px] mb-0 text-[12px] leading-relaxed text-amber-800 dark:text-amber-300 md:col-span-2">
                ⚠ 当前接管监听地址是回环地址：nftables REDIRECT 的落点是入接口地址（节点公网 IP），绑回环时接管连接会被内核直接拒绝、国外流量全通不过去。请改回 0.0.0.0（保存后节点侧也会自动把回环值改写为通配）。
              </p>
            ) : null
          })()}
          <Field label="接管排除端口（一行一个）" hint="发往网关 IP 的这些端口不被接管、直达节点自己的服务。22（SSH）必须在内：SSH 是服务端先说话的协议，被接管后会在握手前断开、把你锁在机器外（真机已发生）。SSH 改过端口的，把新端口填进来。853 与接管口恒被排除，不用填">
            <textarea className="input-field font-mono w-full" rows={2} value={f.protected_ports_text} onChange={e => set('protected_ports_text', e.target.value)} placeholder={'22'} />
          </Field>
          {!parsePorts(f.protected_ports_text).includes(22) && (
            <p className="mt-[-6px] mb-0 text-[12px] leading-relaxed text-rose-700 dark:text-rose-300 md:col-span-2">
              ⚠ 排除集里没有 22：如果这台机的 SSH 还在 22 端口，启用网关后 SSH 连接会被接管、在握手前断开，你会被锁在自己机器外面。除非 SSH 已改到别的端口且那个端口在上面的列表里，否则请把 22 加回来。
            </p>
          )}
          <Field label="备用国内上游 DoH（主上游故障时切换）">
            <input className="input-field font-mono w-full" value={f.cn_upstream_doh_backup} onChange={e => set('cn_upstream_doh_backup', e.target.value)} />
          </Field>
          <Field label="备用国外上游 DNS（host:port）">
            <input className="input-field font-mono w-full" value={f.foreign_upstream_backup} onChange={e => set('foreign_upstream_backup', e.target.value)} />
          </Field>
          <Field label="每来源查询限速（次/秒，令牌桶）" hint="防单个来源（失控 App 或同段陌生人）打满 DoT；正常手机远用不到默认值">
            <input className="input-field font-mono w-full" type="number" min="1" value={f.query_rate_per_sec} onChange={e => set('query_rate_per_sec', Number(e.target.value) || 0)} />
          </Field>
          <Field label="查询突发上限（令牌桶容量）">
            <input className="input-field font-mono w-full" type="number" min="1" value={f.query_burst} onChange={e => set('query_burst', Number(e.target.value) || 0)} />
          </Field>
          <Field label="接管总并发上限（条）">
            <input className="input-field font-mono w-full" type="number" min="1" value={f.max_takeover_conns} onChange={e => set('max_takeover_conns', Number(e.target.value) || 0)} />
          </Field>
          <Field label="单来源接管连接上限（条）">
            <input className="input-field font-mono w-full" type="number" min="1" value={f.max_conns_per_source} onChange={e => set('max_conns_per_source', Number(e.target.value) || 0)} />
          </Field>
          <Field label="探活 URL（经出口请求，连续失败回退直出）">
            <input className="input-field font-mono w-full" value={f.probe_url} onChange={e => set('probe_url', e.target.value)} />
          </Field>
          <Field label="子进程内存上限 MB">
            <input className="input-field font-mono w-full" type="number" min="32" value={f.mem_limit_mb} onChange={e => set('mem_limit_mb', Number(e.target.value) || 0)} />
          </Field>
          <Field label="sing-box 目标版本（Agent 分发）" hint="节点 Agent 从 sing-box 官方 GitHub 发布下载并校验后安装；留空用默认版本。实际在跑的版本看上方状态区，不以这里填的为准">
            <input className="input-field font-mono w-full" value={f._sb_version} onChange={e => set('_sb_version', e.target.value)} placeholder="留空 = 默认版本" />
          </Field>
          <Field label="sing-box 发布包 SHA256（选填）" hint="钉住发布包校验值；填写后必须与官方发布 digest 一致，否则拒绝安装并在状态区报错">
            <input className="input-field font-mono w-full" value={f._sb_sha256} onChange={e => set('_sb_sha256', e.target.value)} placeholder="留空 = 用官方 digest" />
          </Field>
        </div>
      )}

      <div className="mt-5 flex flex-wrap gap-2.5 items-center">
        <button onClick={() => save(enabled)} disabled={busy} className="btn-primary px-5">{busy ? '保存中…' : '保存配置'}</button>
        <button onClick={() => downloadProfile('cellular')} className="btn-secondary px-4">下载 iOS 描述文件（蜂窝）</button>
        <button onClick={() => downloadProfile('all')} className="btn-secondary px-4">下载 iOS 描述文件（蜂窝+WiFi）</button>
        <span className="text-[12px] text-ink-mut">下载链接 10 分钟内有效，且需保持登录。</span>
      </div>
      <p className="mt-2 mb-0 text-[12px] leading-relaxed text-amber-800 dark:text-amber-300">
        ⚠「蜂窝+WiFi」全网版只建议在自己的 Wi-Fi 下使用：酒店、机场等需要登录页的公共 Wi-Fi 装这份会弹不出登录页；少数 Wi-Fi 封 853 端口时 DNS 会解析失败。出门在外请用蜂窝版。
      </p>

      <Modal open={guideOpen} onClose={() => setGuideOpen(false)} title="先收集你的来源网段（首次启用）">
        <div className="text-[13px] leading-relaxed space-y-2.5">
          <p className="m-0">你的来源白名单还是空的。网关靠白名单认人：只放行你手机所在的运营商网段。但这个网段现在还不知道是多少，硬填一个猜的段，要么把自己关在门外，要么放得太宽。</p>
          <p className="m-0">建议第一次这样走：<b>先开观察模式启用</b>——观察模式不拦截任何人，但会把来访问的来源网段记下来；你用手机蜂窝数据正常用几天，卡片上就会列出你实际出现的来源段，点「加入白名单」收紧，再关掉观察模式，就正式了。</p>
          <p className="m-0 text-amber-800 dark:text-amber-300">注意：观察模式期间任何人知道网关域名都能用你的解析和出口，所以只用来收集几天，别长期开着。</p>
          <div className="flex gap-2.5 pt-1 flex-wrap">
            <button type="button" className="btn-primary px-4 text-[13px]"
              onClick={() => { setGuideOpen(false); set('observe_only', true); proceedEnable({ observe_only: true }) }}>
              先开观察模式并启用
            </button>
            <button type="button" className="btn-secondary px-4 text-[13px]"
              onClick={() => { setGuideOpen(false); document.getElementById('cellgw-whitelist')?.scrollIntoView({ behavior: 'smooth', block: 'center' }) }}>
              我自己填白名单
            </button>
            <button type="button" className="btn-secondary px-4 text-[13px]" onClick={() => setGuideOpen(false)}>取消</button>
          </div>
        </div>
      </Modal>

      <Modal open={!!blockers} onClose={() => setBlockers(null)} title={blockers?.allowProceed ? '有几项提醒，确认后再启用' : '这几项没过，先处理再启用'}>
        <div className="text-[13px] leading-relaxed">
          <ul className="mt-0 mb-3 pl-0 list-none space-y-2">
            {(blockers?.items || []).map(it => (
              <li key={it.key} className="flex gap-2">
                <span className="text-rose-600">✗</span>
                <span>
                  <span className="font-medium">{it.label}</span>
                  <span className="text-ink-soft">：{it.detail}</span>
                  {it.fix && <span className="block text-ink-mut">怎么补：{it.fix}</span>}
                </span>
              </li>
            ))}
          </ul>
          <div className="flex gap-2.5 flex-wrap">
            {blockers?.allowProceed && (
              <button type="button" className="btn-primary px-4 text-[13px]"
                onClick={async () => { const cfg = blockers.config; setBlockers(null); await save(true, cfg) }}>
                仍要启用
              </button>
            )}
            <button type="button" className="btn-secondary px-4 text-[13px]" onClick={() => setBlockers(null)}>
              {blockers?.allowProceed ? '先不启用' : '知道了，去处理'}
            </button>
          </div>
        </div>
      </Modal>

      <Modal open={cfOpen} onClose={() => setCfOpen(false)} title="从 Cloudflare 同步网关域名">
        {cfState === null && <div className="text-[13px] text-ink-mut">读取 Cloudflare 域名中…</div>}
        {cfState && !cfState.configured && (
          <div className="text-[13px] leading-relaxed text-amber-800 dark:text-amber-300">
            {cfState.hint || '尚未配置 Cloudflare 凭据'}：请先到「落地仓库」页完成 Cloudflare 配置（蜂窝网关与落地仓库共用同一份 CF 凭据），再回来同步。
          </div>
        )}
        {cfState?.configured && (
          <div className="space-y-4">
            <Field label="域名（Zone）">
              <Select value={cfZoneId} onChange={setCfZoneId} options={(cfState.zones || []).map(z => ({ value: z.id, label: z.name }))} placeholder="选择域名" />
            </Field>
            <Field label="子域名前缀" hint="如 gw → gw.域名；留空表示直接用根域名">
              <input className="input-field font-mono w-full" value={cfPrefix} onChange={e => setCfPrefix(e.target.value)} placeholder="gw" />
            </Field>
            <p className="m-0 text-[12.5px] text-ink-mut leading-relaxed">
              同步会把 <span className="font-mono">{(cfPrefix.trim() ? cfPrefix.trim() + '.' : '') + ((cfState.zones || []).find(z => z.id === cfZoneId)?.name || '…')}</span> 的 A 记录创建/更新为本节点公网 IP（「网关公网 IP」填了用它，留空用节点对外地址），成功后回填到「网关域名」；失败会原样显示 Cloudflare 的报错。
            </p>
            <div className="flex gap-2.5">
              <button type="button" onClick={doCfSync} disabled={cfBusy || !cfZoneId} className="btn-primary px-4 text-[13px]">{cfBusy ? '同步中…' : '同步 A 记录'}</button>
              <button type="button" onClick={() => setCfOpen(false)} className="btn-secondary px-4 text-[13px]">取消</button>
            </div>
          </div>
        )}
      </Modal>

      <div className="mt-4">
        <button type="button" onClick={() => setAndroidOpen(!androidOpen)} className="text-[12.5px] link-accent cursor-pointer bg-transparent border-0 p-0">
          {androidOpen ? '收起 Android 接入说明' : 'Android 接入说明（私人 DNS）'}
        </button>
        {androidOpen && (
          <div className="mt-2 text-[13px] text-ink-soft leading-relaxed border border-line rounded-xl px-4 py-3">
            <p className="m-0 mb-2">Android 私人 DNS 本就是全局设置，蜂窝与 Wi-Fi 下都自动生效，无需另装任何文件——填一次域名即可。</p>
            <ol className="m-0 pl-5 space-y-1.5">
              <li>打开「设置 → 网络和互联网 → 私人 DNS」（部分品牌在「连接与共享」里）。</li>
              <li>选择「指定的私人 DNS 服务提供商主机名」。</li>
              <li>填入网关域名：<span className="font-mono font-semibold text-ink">{f.domain || '（先在上面填好并保存）'}</span></li>
              <li>保存后用蜂窝数据验收：国内站应显示运营商出口，国外站走所选出口。</li>
              <li>注意：Android 私人 DNS 对 Wi-Fi 同样生效；若当前 Wi-Fi 到不了网关 853 端口，系统会提示私人 DNS 不可用，切回「自动」即可，回到蜂窝下再改回来。</li>
            </ol>
          </div>
        )}
      </div>
    </section>
  )
}
