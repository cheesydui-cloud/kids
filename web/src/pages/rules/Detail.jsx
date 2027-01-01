import { useState, useEffect } from 'react'
import { useParams, Link, useNavigate, useLocation } from 'react-router-dom'
import { api } from '../../lib/api'
import { fmtBytes } from '../../lib/fmt'
import { Layout, useToast, useBlur } from '../../components/Layout'
import { Loading, Empty, Badge, ProtoBadge, ModeBadge, SensText, useConfirm, ExitKindBadge, RuleTrafficLines } from '../../components/ui'
import { TableBox, TopbarTitle } from '../../components/page'
import { copyToClipboard } from '../../lib/clipboard'
import { formatRelayCopyText } from '../../lib/relayCopy'
import { RuleFormModal, ruleToForm, ruleFormToPayload } from '../../components/RuleFormModal'
import { LineGroupDrawer, GroupCreateModal } from '../../components/LineGroupDrawer'

export default function RulesDetail() {
  const { id } = useParams()
  const navigate = useNavigate()
  const location = useLocation()
  // Set by the list page's row click so "返回规则列表" restores its filter/search
  // instead of landing on a bare, unfiltered list.
  const backTo = `/rules${location.state?.rulesQuery || ''}`
  const [data, setData] = useState(null)
  const [loading, setLoading] = useState(true)
  const [showEdit, setShowEdit] = useState(false)
  const [showGroupDrawer, setShowGroupDrawer] = useState(false)
  const [showCreateGroup, setShowCreateGroup] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [bindings, setBindings] = useState([])
  const toast = useToast()
  const blurred = useBlur()
  const confirm = useConfirm()

  const load = () => {
    setLoading(true)
    setLoadError('')
    api.get(`/rules/${id}`).then(setData).catch((e) => setLoadError(e?.message || '加载失败')).finally(() => setLoading(false))
    api.get('/node-bindings').then(d => setBindings(d?.bindings || [])).catch(console.error)
  }
  useEffect(() => { load() }, [id])

  if (loading) return <Layout><Loading /></Layout>
  if (!data) {
    return (
      <Layout>
        <Empty title={loadError ? '加载失败' : '规则不存在'} desc={loadError}>
          <button onClick={load} className="btn-secondary text-xs mt-3">重试</button>
        </Empty>
      </Layout>
    )
  }

  const { rule, hops = [], nodes = [], node_by_id = {} } = data
  const node = node_by_id[rule.node_id]

  const saveEdit = async (form) => {
    await api.put(`/rules/${rule.id}`, ruleFormToPayload(form))
    toast('已保存并重下发'); setShowEdit(false); load()
  }

  const deleteRule = async () => {
    if (!(await confirm({ title: '删除规则', message: `确认删除规则「${rule.name}」？`, confirmText: '删除', danger: true }))) return
    try { await api.del(`/rules/${rule.id}`); toast('已删除'); navigate(backTo) } catch (err) { toast(err.message, 'error') }
  }

  const toggleRule = async () => {
    const nextOff = !rule.disabled
    if (nextOff && !(await confirm({
      title: '停用规则',
      message: `停用「${rule.name}」后入口不再转发，配置还在。`,
      confirmText: '停用',
    }))) return
    try {
      await api.post(`/rules/${rule.id}/toggle`)
      toast(nextOff ? '已停用' : '已启用')
      load()
    } catch (err) { toast(err.message, 'error') }
  }

  return (
    <Layout>
      <TopbarTitle title={rule.name || '规则详情'} />
      {/* Entry info */}
      <div className="card mb-5">
        <div className="card-header"><h3 className="text-sm font-bold">入口</h3><span className="text-xs text-ink-mut">复制给客户端</span></div>
        <div className="p-5">
          {rule.entry ? (
            <div className="space-y-2">
              <div className="flex items-center gap-2.5 bg-[#0e1117] rounded-lg px-4 py-3">
                <span className="text-[11px] font-semibold uppercase tracking-wider text-gray-500">ENTRY</span>
                {rule.entry_node_id && node_by_id[rule.entry_node_id] && <span className="bg-transparent text-indigo-200 border-[1.5px] border-indigo-400/45 text-[11px] font-semibold px-2 py-0.5 rounded">{node_by_id[rule.entry_node_id].name}</span>}
                <span className="text-[#e8edf4] font-mono text-sm font-semibold flex-1"><SensText blurred={blurred}>{rule.entry}</SensText></span>
                <button onClick={() => copyToClipboard(rule.entry).then(() => toast('入口地址已复制')).catch(() => toast('复制失败', 'error'))}
                  className="ml-auto bg-[#1c242f] border border-[#2a3340] text-[#aeb9c7] h-7 px-2.5 rounded text-xs flex items-center gap-1.5 hover:bg-[#26323f] hover:text-[#e8edf4]">
                  <svg className="w-3.5 h-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15V5a2 2 0 0 1 2-2h10"/></svg>
                  复制
                </button>
              </div>
              {rule.entry_v6 && (
                <div className="flex items-center gap-2.5 bg-[#0e1117] rounded-lg px-4 py-3">
                  <span className="text-[11px] font-semibold uppercase tracking-wider text-gray-500">ENTRY (v6)</span>
                  <span className="text-[#e8edf4] font-mono text-sm font-semibold flex-1"><SensText blurred={blurred}>{rule.entry_v6}</SensText></span>
                  <button onClick={() => copyToClipboard(rule.entry_v6).then(() => toast('入口地址已复制')).catch(() => toast('复制失败', 'error'))}
                    className="ml-auto bg-[#1c242f] border border-[#2a3340] text-[#aeb9c7] h-7 px-2.5 rounded text-xs flex items-center gap-1.5 hover:bg-[#26323f] hover:text-[#e8edf4]">
                    <svg className="w-3.5 h-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15V5a2 2 0 0 1 2-2h10"/></svg>
                    复制
                  </button>
                </div>
              )}
              {/* Relay proxy URI: the landing/custom proxy with its host:port
                  rewritten to the entry endpoint, so a client dials the relay. */}
              {rule.relay_uri && (
                <div className="flex items-center gap-2.5 bg-[#0e1117] rounded-lg px-4 py-3">
                  <span className="text-[11px] font-semibold uppercase tracking-wider text-gray-500">PROXY</span>
                  <span className="text-[#e8edf4] font-mono text-sm font-semibold flex-1 truncate"><SensText blurred={blurred}>{rule.relay_uri}</SensText></span>
                  <button onClick={() => {
                    const text = formatRelayCopyText(rule.relay_uri, {
                      username: rule.owner_name || '',
                      ruleName: rule.name || '',
                      // 用户下发落地到期，不是落地仓库到期
                      expiresAt: rule.landing_expires_at || 0,
                    }) || rule.relay_uri
                    copyToClipboard(text).then(() => toast('代理 URI 已复制')).catch(() => toast('复制失败', 'error'))
                  }}
                    className="ml-auto bg-[#1c242f] border border-[#2a3340] text-[#aeb9c7] h-7 px-2.5 rounded text-xs flex items-center gap-1.5 hover:bg-[#26323f] hover:text-[#e8edf4]">
                    <svg className="w-3.5 h-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round"><rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15V5a2 2 0 0 1 2-2h10"/></svg>
                    复制
                  </button>
                </div>
              )}
            </div>
          ) : <span className="text-ink-mut text-sm">尚未分配入口</span>}
          <div className="grid grid-cols-[90px_1fr] gap-4 items-center mt-5 text-sm">
            <span className="text-ink-soft font-semibold">名称</span>
            <span className="font-semibold inline-flex items-center gap-2">{rule.name}{rule.disabled && <Badge color="amber">已停用</Badge>}</span>
            {rule.owner_id?.Valid && <><span className="text-ink-soft font-semibold">用户</span>
            <span className="font-semibold">
              <Link to={`/users/${rule.owner_id.Int64}`} className="link-accent hover:underline">{rule.owner_name}</Link>
            </span></>}
            <span className="text-ink-soft font-semibold">节点</span>
            <span className="inline-flex items-center gap-1.5 font-mono">
              {node ? <Link to={`/nodes/${node.id}`} className="link-accent hover:underline">{node.name}</Link> : `#${rule.node_id}`}
            </span>
            <span className="text-ink-soft font-semibold">协议</span>
            <span><ProtoBadge proto={rule.proto} /></span>
            <span className="text-ink-soft font-semibold">出口</span>
            <span className="font-mono inline-flex items-center gap-2">
              <ExitKindBadge kind={rule.exit_kind} protocol={rule.landing_protocol} />
              <SensText blurred={blurred}>{rule.exit || '--'}</SensText>
              {rule.exit_kind === 'landing' && rule.landing_name && <span className="text-ink-mut text-xs font-sans">{rule.landing_name}</span>}
            </span>
            <span className="text-ink-soft font-semibold">流量</span>
            <RuleTrafficLines rule={rule} />
            {rule.comment && <>
              <span className="text-ink-soft font-semibold">备注</span>
              <span className="text-ink-soft">{rule.comment}</span>
            </>}
          </div>
        </div>
      </div>

      {/* Hop table */}
      <div className="card mb-5">
        <div className="card-header">
          <h3 className="text-sm font-bold">各跳状态</h3>
          <span className="text-xs text-ink-mut">{hops.length} 跳</span>
        </div>
        {hops.length ? (
          <TableBox>
          <table className="tbl">
            <thead><tr><th className="w-10">#</th><th>节点</th><th>所属段</th><th>监听端口</th><th>目标</th><th>模式</th><th>流量</th><th className="text-right">操作</th></tr></thead>
            <tbody>
              {hops.map(h => {
                const hopNode = node_by_id?.[h.node_id]
                const viaNode = node_by_id?.[h.via_node_id]
                return (
                  <tr key={h.position}>
                    <td className="font-mono text-xs text-ink-mut">{h.position + 1}</td>
                    <td className="font-semibold"><Link to={`/nodes/${h.node_id}`} className="link-accent hover:underline">{hopNode?.name || `#${h.node_id}`}</Link></td>
                    <td className="font-mono text-xs text-ink-soft">{viaNode?.name || `#${h.via_node_id}`}</td>
                    <td className="font-mono">:{h.listen_port}</td>
                    <td className="font-mono"><SensText blurred={blurred}>{h.target_host ? `${h.target_host}:${h.target_port}` : '--'}</SensText></td>
                    <td><ModeBadge mode={h.mode} /></td>
                    <td className="font-mono text-xs text-ink-mut">{fmtBytes(h.total_bytes)}</td>
                    <td className="text-right">
                      <ReallocateForm ruleId={rule.id} position={h.position} onDone={load} />
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
          </TableBox>
        ) : <Empty title="暂无跳数据" />}
      </div>

      {/* Line group */}
      <div className="card mb-5">
        <div className="card-header">
          <h3 className="text-sm font-bold">线路组（多线路自动切换）</h3>
          {rule.line_group && (
            <span className="text-xs text-ink-mut">
              {rule.line_group.mode === 'auto' ? '自动' : '锁定'} · {rule.line_group.candidate_count} 条候选{rule.line_group.drift ? ' · 已暂停（链被手动修改）' : ''}
            </span>
          )}
        </div>
        <div className="p-5">
          {rule.line_group ? (
            <div className="flex items-center gap-3 flex-wrap">
              <span className="text-sm text-ink-soft">当前生效链质量档位：{({ smooth: '顺畅', normal: '一般', congested: '拥挤', down: '不通', unknown: '未测' })[rule.line_group.active_grade] || '未测'}</span>
              <button onClick={() => setShowGroupDrawer(true)} className="btn-primary text-xs">管理线路组</button>
              <Link to={`/topology?group=${rule.line_group.id}`} className="link-accent text-[13px] hover:underline">在拓扑页查看</Link>
            </div>
          ) : (
            <div className="flex items-center gap-3 flex-wrap">
              <span className="text-sm text-ink-soft">这条规则还没有线路组。建组后可配置多条候选链，故障或拥挤时自动切换（全局开关在系统设置）。</span>
              <button onClick={() => setShowCreateGroup(true)} className="btn-primary text-xs">创建线路组</button>
            </div>
          )}
        </div>
      </div>

      {/* Actions */}
      <div className="flex items-center gap-3 flex-wrap mt-5">
        <button onClick={() => setShowEdit(true)} className="btn-primary text-xs">编辑规则</button>
        <button onClick={toggleRule} className="btn-secondary text-xs">{rule.disabled ? '启用规则' : '停用规则'}</button>
        <button onClick={deleteRule} className="btn-danger text-xs">删除规则</button>
        <Link to={backTo} className="link-accent text-[13px] hover:underline inline-flex items-center gap-1">
          <svg className="w-4 h-4" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.2" strokeLinecap="round" strokeLinejoin="round"><path d="M19 12H5M12 19l-7-7 7-7"/></svg>
          返回规则列表
        </Link>
      </div>

      <RuleFormModal
        open={showEdit} onClose={() => setShowEdit(false)} title="编辑规则" submitLabel="保存并重下发"
        nodes={nodes} bindings={bindings} initial={ruleToForm(rule)} onSubmit={saveEdit} users={data?.users || []} />

      {showGroupDrawer && rule.line_group && (
        <LineGroupDrawer groupId={rule.line_group.id} admin nodes={nodes}
          onClose={() => setShowGroupDrawer(false)} onChanged={load} />
      )}
      <GroupCreateModal open={showCreateGroup} rule={rule} admin nodes={nodes}
        onClose={() => setShowCreateGroup(false)} onCreated={() => { setShowCreateGroup(false); load() }} />
    </Layout>
  )
}

function ReallocateForm({ ruleId, position, onDone }) {
  const [port, setPort] = useState('')
  const [loading, setLoading] = useState(false)
  const toast = useToast()

  const submit = async (e) => {
    e.preventDefault()
    setLoading(true)
    try {
      await api.post(`/rules/${ruleId}/hops/${position}/reallocate`, { port: port ? Number(port) : undefined })
      toast('端口已重分配')
      setPort('')
      onDone()
    } catch (err) { toast(err.message, 'error') } finally { setLoading(false) }
  }

  return (
    <form onSubmit={submit} className="inline-flex items-center gap-1.5">
      <input className="input-field font-mono" type="number" min="1" max="65535" value={port} onChange={e => setPort(e.target.value)} placeholder="随机" style={{ width: 90, height: 28, fontSize: 12, padding: '0 6px' }} />
      <button type="submit" disabled={loading} className="btn-secondary text-xs">换端口</button>
    </form>
  )
}

