import { useState, useEffect, Fragment } from 'react'
import { Link } from 'react-router-dom'
import { api } from '../lib/api'
import { Layout, useToast } from '../components/Layout'
import { Loading, Empty, Badge, CopyText, Modal, DateInput, Select } from '../components/ui'
import { PageHeader, Panel, PanelToolbar, ToolbarButton, ToolbarActions, TableScroll, SearchInput } from '../components/page'
import FolderBar, { MoveToFolderModal } from '../components/FolderBar'
import { parseURIsWithStats, tryParseURI, extractUserPass, tryParseNaiveHTTPS, isAuthFormProtocol, buildSimpleAuthURI, rewriteRepoShareURI, repoShareHost } from '../lib/landing'
import { fmtDate, fmtDateInput, expiryBadge, fmtTrafficGB, unixFromDateInput } from '../lib/fmt'
import { useIsMobile } from '../lib/useIsMobile'

export default function NodeRepo() {
  const [list, setList] = useState(null)
  const [folders, setFolders] = useState([])
  const [ungrouped, setUngrouped] = useState(0)
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState('')
  const [showForm, setShowForm] = useState(false)
  const [showBulk, setShowBulk] = useState(false)
  const [showMove, setShowMove] = useState(false)
  const [editing, setEditing] = useState(null)
  const [search, setSearch] = useState('')
  const [folderFilter, setFolderFilter] = useState('') // '' all | '0' ungrouped | folder id
  const [attn, setAttn] = useState('') // '' | soon | expired | used | cf
  const [sel, setSel] = useState(new Set())
  const [deleteAsk, setDeleteAsk] = useState(null)
  const [showAssign, setShowAssign] = useState(false)
  const [dragIndex, setDragIndex] = useState(null)
  const [usersFor, setUsersFor] = useState(null) // node entry when modal open
  const [usersList, setUsersList] = useState(null)
  const [usersLoading, setUsersLoading] = useState(false)
  const [changeIPFor, setChangeIPFor] = useState(null)
  const [busyId, setBusyId] = useState(null) // probe/resync in flight
  const toast = useToast()
  const isMobile = useIsMobile()

  const loadFolders = () => api.get('/node-repo-folders').then(d => {
    setFolders(d?.folders || [])
    setUngrouped(d?.ungrouped || 0)
  }).catch(() => {})

  const load = () => {
    setLoading(true)
    setLoadError('')
    Promise.all([
      api.get('/node-repo').then(d => setList(d?.nodes || [])),
      loadFolders(),
    ]).catch((e) => setLoadError(e?.message || '加载失败')).finally(() => setLoading(false))
  }
  useEffect(() => { load() }, [])

  const askDelete = (entries) => {
    if (!entries?.length) { toast('请先勾选要删除的节点', 'error'); return }
    setDeleteAsk(entries)
  }

  const runDelete = async (cascade) => {
    const entries = deleteAsk || []
    setDeleteAsk(null)
    if (!entries.length) return
    try {
      if (entries.length === 1) {
        await api.del(`/node-repo/${entries[0].id}?cascade=${cascade ? 1 : 0}`)
        toast(cascade ? '已删除，并停用对应用户规则' : '已从仓库删除')
      } else {
        const d = await api.post('/node-repo/batch-delete', { ids: entries.map(n => n.id), cascade })
        toast(cascade ? `已删除 ${d?.count ?? entries.length} 个，并停用对应用户规则` : `已从仓库删除 ${d?.count ?? entries.length} 个`)
      }
      setSel(new Set())
      load()
    } catch (err) { toast(err.message, 'error') }
  }

  const openUsers = async (n) => {
    setUsersFor(n)
    setUsersList(null)
    setUsersLoading(true)
    try {
      const d = await api.get(`/node-repo/${n.id}/users`)
      setUsersList(d?.users || [])
    } catch (err) {
      toast(err.message, 'error')
      setUsersFor(null)
    } finally {
      setUsersLoading(false)
    }
  }

  const notifyCF = (cf) => {
    if (!cf?.attempted) return
    if (cf.ok) toast(`CF：${cf.message || '已同步'}${cf.ip ? ' · ' + cf.ip : ''}`)
    else toast(`CF 同步失败：${cf.message || '未知错误'}`, 'error')
  }

  const probeDNS = async (n) => {
    setBusyId(n.id)
    try {
      const d = await api.get(`/node-repo/${n.id}/probe-dns`)
      setList(cur => (cur || []).map(x => x.id === n.id ? {
        ...x,
        dns_probe_status: d.status || '',
        dns_probe_message: d.message || '',
        dns_probe_ip: d.dns_probe_ip || (d.resolved || [])[0] || '',
        dns_probe_at: Math.floor(Date.now() / 1000),
      } : x))
      if (d.status === 'match') toast(d.message || '解析一致')
      else if (d.status === 'mismatch') toast(d.message || '解析不一致', 'error')
      else if (d.status === 'fail') toast(d.message || '解析失败', 'error')
      else toast(d.message || '已检查')
    } catch (err) { toast(err.message, 'error') }
    finally { setBusyId(null) }
  }

  const resyncCF = async (n) => {
    setBusyId(n.id)
    try {
      const d = await api.post(`/node-repo/${n.id}/cf-resync`)
      notifyCF(d?.cf_sync)
      load()
    } catch (err) { toast(err.message, 'error') }
    finally { setBusyId(null) }
  }

  const folderName = (id) => folders.find(f => f.id === id)?.name || ''

  const moveToFolder = async (folderId) => {
    if (sel.size === 0) { toast('请先勾选节点', 'error'); return }
    await api.post('/node-repo/batch-group', { ids: [...sel], group_id: folderId })
    const label = folderId ? (folderName(folderId) || '分组') : '未分组'
    toast(folderId ? `已移入「${label}」` : '已移出到未分组')
    setSel(new Set())
    setShowMove(false)
    load()
  }

  const toggleSel = (id) => setSel(s => {
    const next = new Set(s)
    if (next.has(id)) next.delete(id); else next.add(id)
    return next
  })

  if (loading) return <Layout><Loading /></Layout>

  const q = search.trim().toLowerCase()
  let filtered = list || []
  if (folderFilter === '0') filtered = filtered.filter(n => !(n.group_id > 0))
  else if (folderFilter) filtered = filtered.filter(n => String(n.group_id) === String(folderFilter))
  if (q) filtered = filtered.filter(n =>
    [n.name, n.protocol, `${n.host}:${n.port}`, n.backend_ip, n.cf_record_name, n.remark, n.group_name].some(v => (v || '').toLowerCase().includes(q)))

  const searched = filtered
  const machinesAll = groupByMachine(searched)
  const machines = attn ? machinesAll.filter(g => g.members.some(n => attnMatch(n, attn))) : machinesAll
  const visibleRows = machines.flatMap(g => g.members)

  const toggleSelAll = () => setSel(s =>
    s.size === visibleRows.length && visibleRows.length > 0 ? new Set() : new Set(visibleRows.map(n => n.id)))

  const toggleSelGroup = (members) => {
    const ids = members.map(n => n.id)
    setSel(s => {
      const next = new Set(s)
      const allOn = ids.every(id => next.has(id))
      ids.forEach(id => allOn ? next.delete(id) : next.add(id))
      return next
    })
  }

  // 搜索 / 分组 / 状态过滤时不能拖：saveOrder 以可见行为全量顺序，子集视图会丢掉其它行。
  const draggable = !q && !folderFilter && !attn
  const saveOrder = async (visibleGroups) => {
    const visibleIds = visibleGroups.flatMap(g => g.members.map(n => n.id))
    const hiddenIds = (list || []).filter(n => !visibleIds.includes(n.id)).map(n => n.id)
    const allIds = [...hiddenIds, ...visibleIds]
    const byId = Object.fromEntries((list || []).map(n => [n.id, n]))
    setList(allIds.map(id => byId[id]).filter(Boolean))
    try { await api.post('/node-repo/reorder', { ids: allIds }); toast('顺序已保存') } catch (err) { toast(err.message, 'error'); load() }
  }
  const onDrop = async (toIndex) => {
    if (dragIndex === null || dragIndex === toIndex) { setDragIndex(null); return }
    const next = [...machines]
    const [moved] = next.splice(dragIndex, 1)
    next.splice(toIndex, 0, moved)
    setDragIndex(null)
    saveOrder(next)
  }

  const machineMembers = (members) => {
    const id = members[0]?.machine_id
    if (id > 0) {
      const all = (list || []).filter(n => n.machine_id === id)
      if (all.length) return all
    }
    return members
  }
  const changeIPForMachine = (members) => {
    const all = machineMembers(members)
    const lead = all.find(n => looksDomain(n.host) || n.cf_sync || n.cf_record_name) || all[0]
    setChangeIPFor({ node: lead, siblings: all })
  }

  return (
    <Layout>
      <div className="h-full flex flex-col">
      <PageHeader title="落地仓库" count={list?.length || 0} unit="个" />
      <p className="text-[12.5px] text-ink-mut -mt-2 mb-3">这里是模板。换 IP 只改 Cloudflare。已分配用户的到期不会被覆盖，需要时在编辑里点「同步到期」。改域名或端口才会改用户规则。</p>
      <Panel fill>
        <PanelToolbar>
          <FolderBar
            folders={folders}
            ungrouped={ungrouped}
            total={(list || []).length}
            filter={folderFilter}
            onFilter={f => { setFolderFilter(f); setSel(new Set()) }}
            onCreate={async (name) => { await api.post('/node-repo-folders', { name }); await loadFolders() }}
            onRename={async (id, name) => { await api.patch(`/node-repo-folders/${id}`, { name }); await loadFolders(); load() }}
            onDelete={async (id) => { await api.del(`/node-repo-folders/${id}`); await loadFolders(); load() }}
          />
          <SearchInput value={search} onChange={setSearch} placeholder="搜索名称、协议、地址、记录名…" />
          <Select
            value={attn}
            onChange={v => { setAttn(v); setSel(new Set()) }}
            options={ATTN_OPTS}
            className="w-[148px]"
          />
          {sel.size > 0 && (
            <>
              <button onClick={() => setShowAssign(true)} className="btn-secondary !h-[30px] text-xs">分配给用户 ({sel.size})</button>
              <button onClick={() => setShowMove(true)} className="btn-secondary !h-[30px] text-xs">移入分组 ({sel.size})</button>
              <button onClick={() => askDelete((list || []).filter(n => sel.has(n.id)))} className="btn-danger-sm">删除选中 {sel.size}</button>
            </>
          )}
          <ToolbarActions>
            <ToolbarButton onClick={() => setShowBulk(true)} secondary>批量导入</ToolbarButton>
            <ToolbarButton onClick={() => { setEditing(null); setShowForm(true) }}>＋ 添加节点</ToolbarButton>
          </ToolbarActions>
        </PanelToolbar>

        <TableScroll>
        {loadError ? (
          <Empty title="加载失败" desc={loadError}>
            <button onClick={load} className="btn-secondary text-xs mt-3">重试</button>
          </Empty>
        ) : !list || list.length === 0 ? (
          <Empty title="暂无节点" desc="点击右上角「添加节点」将预先准备好的代理节点录入落地仓库。" />
        ) : machines.length === 0 ? (
          <Empty title="无匹配节点" desc="试试别的关键词或分组。" />
        ) : (<>
          {!isMobile && <table className="tbl">
            <thead><tr>
              <th className="w-8"><input type="checkbox"
                checked={visibleRows.length > 0 && sel.size === visibleRows.length} onChange={toggleSelAll} /></th>
              <th>名称</th><th>分组</th><th>协议</th><th>地址</th><th>使用</th><th>到期时间</th><th>备注</th><th className="text-right">操作</th></tr></thead>
            <tbody>
              {machines.map((g, gi) => {
                const multi = g.members.length > 1
                const allOn = g.members.every(n => sel.has(n.id))
                const cfLead = machineCFLead(g.members)
                const canChangeIP = g.members.some(n => looksDomain(n.host) || n.cf_sync || n.cf_record_name)
                return (
                  <Fragment key={g.key}>
                    {multi && (
                      <tr
                        className={`repo-machine ${dragIndex === gi ? 'opacity-50' : ''}`}
                        onDragOver={draggable ? e => e.preventDefault() : undefined}
                        onDrop={draggable ? () => onDrop(gi) : undefined}>
                        <td>
                          <input type="checkbox" checked={allOn} onChange={() => toggleSelGroup(g.members)} />
                        </td>
                        <td colSpan={7}>
                          <div className="flex items-center gap-2.5 flex-wrap py-0.5">
                            {draggable && <span className="text-ink-mut select-none cursor-move" title="拖拽整台机器"
                              draggable onDragStart={() => setDragIndex(gi)}>⠿</span>}
                            <span className="font-semibold">{g.name}</span>
                            {g.members[0].group_name ? <Badge color="blue">{g.members[0].group_name}</Badge> : null}
                            {g.ip && <span className="font-mono text-[12px] text-ink-mut">{g.ip}</span>}
                            {cfLead && <CFStatus n={cfLead} onRetry={() => resyncCF(cfLead)} busy={busyId === cfLead.id} />}
                            <ProbeMark n={cfLead || g.members.find(x => x.dns_probe_at > 0)} />
                            <span className="text-[11.5px] text-ink-mut">{g.members.length} 个协议</span>
                          </div>
                        </td>
                        <td className="text-right">
                          {canChangeIP && (
                            <button type="button" onClick={() => changeIPForMachine(g.members)} className={rowBtnPrimary} title="同一 IP 的协议一起改">
                              改 IP
                            </button>
                          )}
                        </td>
                      </tr>
                    )}
                    {g.members.map(n => (
                      <tr
                        key={n.id}
                        className={`${multi ? 'repo-proto' : ''} ${!multi && dragIndex === gi ? 'opacity-50' : ''}`}
                        onDragOver={!multi && draggable ? e => e.preventDefault() : undefined}
                        onDrop={!multi && draggable ? () => onDrop(gi) : undefined}>
                        <td>
                          {multi
                            ? <input type="checkbox" checked={sel.has(n.id)} onChange={() => toggleSel(n.id)} />
                            : <input type="checkbox" checked={sel.has(n.id)} onChange={() => toggleSel(n.id)} />}
                        </td>
                        <td className="font-semibold whitespace-nowrap">
                          {!multi && draggable && <span className="text-ink-mut mr-1.5 select-none cursor-move font-normal" title="拖拽排序"
                            draggable onDragStart={() => setDragIndex(gi)}>⠿</span>}
                          {multi ? <span className="text-ink-mut font-normal pl-4">↳</span> : n.name}
                        </td>
                        <td className="text-xs">{multi ? <span className="text-ink-mut">—</span> : (n.group_name ? <Badge color="blue">{n.group_name}</Badge> : <span className="text-ink-mut">—</span>)}</td>
                        <td className="font-mono text-xs text-ink-soft">{n.protocol || '—'}</td>
                        <td className="text-xs">
                          {multi
                            ? <span className="font-mono text-[12.5px]">{n.host}:{n.port}</span>
                            : <AddrCell n={n} onRetry={() => resyncCF(n)} busy={busyId === n.id} />}
                        </td>
                        <td className="text-xs">
                          {(n.user_count || 0) > 0 ? (
                            <button type="button" onClick={() => openUsers(n)}
                              className="inline-flex items-center px-2 py-0.5 rounded-full text-[11.5px] font-semibold border-[1.5px] bg-transparent text-[color:var(--brand-from)] border-[color:var(--brand-from)] hover:-translate-y-px transition-all"
                              title="查看使用此落地的用户">
                              {n.user_count} 人
                            </button>
                          ) : (
                            <span className="text-ink-mut">—</span>
                          )}
                        </td>
                        <td className="text-xs">
                          {n.expires_at > 0 ? (
                            <span className="inline-flex items-center gap-1.5">{fmtDate(n.expires_at)}{(() => { const b = expiryBadge(n.expires_at); return b ? <Badge color={b.color}>{b.label}</Badge> : null })()}</span>
                          ) : <span className="text-ink-mut">—</span>}
                        </td>
                        <td className="text-xs text-ink-soft">{n.remark || '—'}</td>
                        <td className="text-right">
                          <RowActions
                            n={n}
                            busy={busyId === n.id}
                            hideChangeIP={multi}
                            onProbe={() => probeDNS(n)}
                            onChangeIP={() => changeIPForMachine(g.members)}
                            onEdit={() => { setEditing(n); setShowForm(true) }}
                            onDelete={() => askDelete([n])}
                          />
                        </td>
                      </tr>
                    ))}
                  </Fragment>
                )
              })}
            </tbody>
          </table>}
          {isMobile && <div>
            {machines.map(g => {
              const multi = g.members.length > 1
              const cfLead = machineCFLead(g.members)
              return (
                <div key={g.key} className="mobile-card">
                  {multi && (
                    <div className="flex items-center justify-between mb-2 gap-2">
                      <label className="flex items-center gap-2 font-semibold min-w-0">
                        <input type="checkbox" checked={g.members.every(n => sel.has(n.id))} onChange={() => toggleSelGroup(g.members)} />
                        <span className="truncate">{g.name}</span>
                      </label>
                      <div className="flex items-center gap-1.5 flex-wrap justify-end">
                        {g.members[0].group_name && <Badge color="blue">{g.members[0].group_name}</Badge>}
                        {g.members.some(n => looksDomain(n.host) || n.cf_sync || n.cf_record_name) && (
                          <button type="button" onClick={() => changeIPForMachine(g.members)} className={rowBtnPrimary}>改 IP</button>
                        )}
                      </div>
                    </div>
                  )}
                  {multi && (
                    <div className="flex items-center gap-2 flex-wrap mb-2">
                      {g.ip && <span className="font-mono text-[12px] text-ink-mut">{g.ip}</span>}
                      {cfLead && <CFStatus n={cfLead} onRetry={() => resyncCF(cfLead)} busy={busyId === cfLead.id} />}
                      <ProbeMark n={cfLead || g.members.find(x => x.dns_probe_at > 0)} />
                    </div>
                  )}
                  {g.members.map(n => (
                    <div key={n.id} className={multi ? 'pl-1 pt-2 mt-2 border-t border-line-soft' : ''}>
                      <div className="flex items-center justify-between mb-1">
                        <label className="flex items-center gap-2 font-semibold">
                          <input type="checkbox" checked={sel.has(n.id)} onChange={() => toggleSel(n.id)} />
                          {multi ? (n.protocol || n.name) : n.name}
                        </label>
                        <RowActions
                          n={n}
                          busy={busyId === n.id}
                          hideChangeIP={multi}
                          onProbe={() => probeDNS(n)}
                          onChangeIP={() => changeIPForMachine(g.members)}
                          onEdit={() => { setEditing(n); setShowForm(true) }}
                          onDelete={() => askDelete([n])}
                          compact
                        />
                      </div>
                      <div className="mt-1.5 space-y-1">
                        <div className="font-mono text-[12.5px] text-ink">{n.host}:{n.port}</div>
                        {!multi && (n.backend_ip || n.cf_sync) && (
                          <div className="flex items-center gap-2 flex-wrap">
                            {n.backend_ip && <span className="font-mono text-[12px] text-ink-mut">{n.backend_ip}</span>}
                            <CFStatus n={n} onRetry={() => resyncCF(n)} busy={busyId === n.id} />
                            <ProbeMark n={n} />
                          </div>
                        )}
                        <div className="flex items-center gap-2 text-xs text-ink-soft flex-wrap">
                          {!multi && n.group_name && <Badge color="blue">{n.group_name}</Badge>}
                          <span className="font-mono">{n.protocol || '—'}</span>
                          {(n.user_count || 0) > 0 ? (
                            <button type="button" onClick={() => openUsers(n)}
                              className="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] font-semibold border-[1.5px] bg-transparent text-[color:var(--brand-from)] border-[color:var(--brand-from)]">
                              {n.user_count} 人
                            </button>
                          ) : (
                            <span className="text-ink-mut">未使用</span>
                          )}
                          {n.expires_at > 0 && (
                            <span className="inline-flex items-center gap-1">
                              {fmtDate(n.expires_at)}
                              {(() => { const b = expiryBadge(n.expires_at); return b ? <Badge color={b.color}>{b.label}</Badge> : null })()}
                            </span>
                          )}
                          {n.remark && <span className="text-ink-mut">{n.remark}</span>}
                        </div>
                      </div>
                    </div>
                  ))}
                </div>
              )
            })}
          </div>}
        </>)}
        </TableScroll>
      </Panel>
      </div>

      {showForm && (
        <NodeRepoForm
          node={editing}
          folders={folders}
          onClose={() => setShowForm(false)}
          onDone={() => { setShowForm(false); load() }}
        />
      )}

      {usersFor && (
        <Modal open onClose={() => setUsersFor(null)} title={`${usersFor.name} · ${usersFor.host}:${usersFor.port}`} wide>
          <div className="space-y-3">
            <p className="text-[13px] text-ink-soft">
              {usersLoading ? '加载中…' : `${(usersList || []).length} 个用户正在使用此落地`}
            </p>
            {usersLoading ? (
              <div className="py-8 text-center text-ink-mut text-sm">加载中…</div>
            ) : !usersList?.length ? (
              <div className="py-8 text-center text-ink-mut text-sm">暂无用户使用</div>
            ) : (
              <div className="overflow-x-auto max-h-[60vh] overflow-y-auto border border-line rounded-xl">
                <table className="tbl">
                  <thead>
                    <tr>
                      <th>用户</th>
                      <th>落地显示名</th>
                      <th>流量</th>
                      <th>规则</th>
                    </tr>
                  </thead>
                  <tbody>
                    {usersList.map(u => (
                      <tr key={u.user_id}>
                        <td className="font-semibold">
                          <Link to={`/users/${u.user_id}`} className="link-accent hover:underline" onClick={() => setUsersFor(null)}>
                            {u.username}
                          </Link>
                        </td>
                        <td className="text-xs text-ink-soft">{u.name_override || u.name || '—'}</td>
                        <td className="text-xs font-mono text-ink-soft">
                          {(u.quota_bytes > 0 || u.cycle_raw > 0)
                            ? fmtTrafficGB(u.cycle_raw || 0, u.quota_bytes)
                            : '—'}
                        </td>
                        <td className="text-xs">{u.rule_count > 0 ? `${u.rule_count} 条` : <span className="text-ink-mut">0</span>}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
            <div className="flex justify-end pt-1">
              <button type="button" onClick={() => setUsersFor(null)}
                className="px-4 py-2 text-[13px] font-semibold rounded-xl border border-line bg-surface hover:bg-raised">
                关闭
              </button>
            </div>
          </div>
        </Modal>
      )}

      {showBulk && (
        <BulkImportForm
          folders={folders}
          onClose={() => setShowBulk(false)}
          onDone={() => { setShowBulk(false); load() }}
        />
      )}
      {showMove && (
        <MoveToFolderModal
          title={`将 ${sel.size} 个节点移入…`}
          folders={folders}
          onClose={() => setShowMove(false)}
          onMove={moveToFolder}
        />
      )}
      {changeIPFor && (
        <ChangeIPModal
          node={changeIPFor.node}
          siblings={changeIPFor.siblings}
          onClose={() => setChangeIPFor(null)}
          onDone={() => { setChangeIPFor(null); load() }}
          notifyCF={notifyCF}
        />
      )}
      {deleteAsk && (
        <DeleteRepoModal
          entries={deleteAsk}
          onClose={() => setDeleteAsk(null)}
          onConfirm={runDelete}
        />
      )}
      {showAssign && (
        <AssignUsersModal
          nodeIds={[...sel]}
          onClose={() => setShowAssign(false)}
          onDone={() => { setShowAssign(false); setSel(new Set()); load() }}
        />
      )}
    </Layout>
  )
}


function looksDomain(host) {
  if (!host) return false
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(host)) return false
  if (host.includes(':')) return false // v6 literal rough
  return /[a-zA-Z]/.test(host)
}

const PROTO_RANK = { ss: 0, vless: 1, vmess: 2, trojan: 3, socks5: 4, naive: 5, mieru: 6, hysteria2: 7, tuic: 8, snell: 9 }

function machineKey(n) {
  if (n.machine_id > 0) return 'm:' + n.machine_id
  const ip = (n.backend_ip || '').trim()
  if (ip) return 'ip:' + ip
  return 'id:' + n.id
}

function machineName(members) {
  const names = [...new Set(members.map(n => (n.name || '').trim()).filter(Boolean))]
  if (names.length === 1) return names[0]
  const compact = names.map(s => s.replace(/[\s_-]+/g, '').toLowerCase())
  if (compact.length > 1 && compact.every(s => s === compact[0])) return names[0]
  return names[0] || members[0]?.host || '未命名'
}

function sortProtocols(members) {
  return [...members].sort((a, b) => {
    const pa = PROTO_RANK[(a.protocol || '').toLowerCase()]
    const pb = PROTO_RANK[(b.protocol || '').toLowerCase()]
    const da = pa === undefined ? 50 : pa
    const db = pb === undefined ? 50 : pb
    if (da !== db) return da - db
    return (a.id || 0) - (b.id || 0)
  })
}

// Same current IPv4 = same machine. Keep first-seen order so drag still works.
function groupByMachine(list) {
  const groups = []
  const index = new Map()
  for (const n of list || []) {
    const key = machineKey(n)
    if (key.startsWith('id:')) {
      groups.push({ key, ip: '', name: n.name || n.host || '未命名', members: [n] })
      continue
    }
    const i = index.get(key)
    if (i === undefined) {
      index.set(key, groups.length)
      groups.push({ key, ip: (n.backend_ip || '').trim(), name: n.name || n.host || '未命名', members: [n] })
    } else {
      groups[i].members.push(n)
    }
  }
  for (const g of groups) {
    if (g.members.length > 1) {
      g.members = sortProtocols(g.members)
      g.name = machineName(g.members)
    }
    const ips = [...new Set(g.members.map(n => (n.backend_ip || '').trim()).filter(Boolean))]
    g.ip = ips.join(' / ')
  }
  return groups
}

const ATTN_OPTS = [
  { value: '', label: '全部状态' },
  { value: 'soon', label: '7 天内到期' },
  { value: 'expired', label: '已过期' },
  { value: 'used', label: '有人在用' },
  { value: 'cf', label: 'CF 失败' },
]

function attnMatch(n, attn) {
  const now = Math.floor(Date.now() / 1000)
  if (attn === 'soon') return n.expires_at > now && n.expires_at <= now + 7 * 86400
  if (attn === 'expired') return n.expires_at > 0 && n.expires_at <= now
  if (attn === 'used') return (n.user_count || 0) > 0
  if (attn === 'cf') return !!n.cf_last_error
  return true
}

function ProbeMark({ n }) {
  if (!n?.dns_probe_at || !n.dns_probe_status || n.dns_probe_status === 'literal_ip') return null
  const color = n.dns_probe_status === 'match' || n.dns_probe_status === 'ok' ? 'green'
    : n.dns_probe_status === 'mismatch' || n.dns_probe_status === 'fail' ? 'red' : 'amber'
  const label = n.dns_probe_status === 'match' ? '解析一致'
    : n.dns_probe_status === 'mismatch' ? '解析不一致'
    : n.dns_probe_status === 'fail' ? '解析失败'
    : '已解析'
  const when = new Date(n.dns_probe_at * 1000).toLocaleString('zh-CN')
  return <Badge color={color} title={`${n.dns_probe_message || label} · ${when}`}>{label}</Badge>
}

function machineCFLead(members) {
  return members.find(n => n.cf_sync) || null
}

const rowBtn = 'inline-flex items-center justify-center h-7 px-2.5 rounded-lg text-[12px] font-semibold border transition-colors disabled:opacity-50 disabled:cursor-not-allowed whitespace-nowrap'
const rowBtnNeutral = `${rowBtn} border-line bg-surface text-ink-soft hover:border-[color:var(--brand-from)] hover:text-[color:var(--brand-from)] hover:-translate-y-px`
const rowBtnPrimary = `${rowBtn} border-line bg-surface text-ink hover:border-[color:var(--brand-from)] hover:text-[color:var(--brand-from)] hover:-translate-y-px`
const rowBtnDanger = `${rowBtn} border-[#d48a8a] bg-surface text-[#b42318] hover:border-[#b42318] hover:-translate-y-px`

function CFStatus({ n, onRetry, busy }) {
  if (!n?.cf_sync) return null
  if (n.cf_last_error) {
    return (
      <button type="button" disabled={busy} onClick={onRetry}
        title={n.cf_last_error}
        className="inline-flex items-center">
        <Badge color="red" className={busy ? 'opacity-50' : 'cursor-pointer hover:brightness-95'}>
          CF 失败{busy ? '…' : ' · 重试'}
        </Badge>
      </button>
    )
  }
  if (n.cf_last_sync_at > 0) {
    return (
      <Badge
        color="green"
        title={`上次同步 ${new Date(n.cf_last_sync_at * 1000).toLocaleString('zh-CN')}${n.cf_last_ip ? ` · ${n.cf_last_ip}` : ''}`}
      >
        CF 已同步
      </Badge>
    )
  }
  return <Badge color="amber">CF 待同步</Badge>
}

function AddrCell({ n, onRetry, busy }) {
  return (
    <div className="min-w-[11rem] py-0.5">
      <div className="font-mono text-[12.5px] text-ink leading-snug">{n.host}:{n.port}</div>
      {(n.backend_ip || n.cf_sync || n.dns_probe_at > 0) && (
        <div className="mt-1 flex items-center gap-2 flex-wrap">
          {n.backend_ip && <span className="font-mono text-[12px] text-ink-mut leading-none">{n.backend_ip}</span>}
          <CFStatus n={n} onRetry={onRetry} busy={busy} />
          <ProbeMark n={n} />
        </div>
      )}
    </div>
  )
}

function RowActions({ n, busy, onProbe, onChangeIP, onEdit, onDelete, compact, hideChangeIP }) {
  const showDNS = looksDomain(n.host)
  const showChangeIP = !hideChangeIP && (showDNS || n.cf_sync || !!n.cf_record_name)
  return (
    <div className={`inline-flex items-center flex-wrap justify-end ${compact ? 'gap-1.5' : 'gap-1.5'}`}>
      {(showDNS || showChangeIP) && (
        <div className="inline-flex items-center gap-1.5">
          {showDNS && (
            <button type="button" disabled={busy} onClick={onProbe} className={rowBtnNeutral} title="解析域名并对比当前 IP">
              检测
            </button>
          )}
          {showChangeIP && (
            <button type="button" onClick={onChangeIP} className={rowBtnPrimary} title="只改当前 IP 并同步 CF">
              改 IP
            </button>
          )}
        </div>
      )}
      <div className="inline-flex items-center gap-1.5">
        {n.uri && (
          <CopyText text={rewriteRepoShareURI(n.uri, { name: n.name, host: n.host, recordName: n.cf_record_name, port: n.port })} hideIcon>
            <span className={`${rowBtnPrimary} cursor-pointer`}>复制</span>
          </CopyText>
        )}
        <button type="button" onClick={onEdit} className={rowBtnPrimary}>编辑</button>
        <button type="button" onClick={onDelete} className={rowBtnDanger}>删除</button>
      </div>
    </div>
  )
}

function ChangeIPModal({ node, siblings = [], onClose, onDone, notifyCF }) {
  const [ip, setIP] = useState(node?.backend_ip || '')
  const [saving, setSaving] = useState(false)
  const toast = useToast()
  const peers = (siblings.length ? siblings : [node]).filter(Boolean)
  const submit = async (e) => {
    e.preventDefault()
    const v = ip.trim()
    if (!/^\d{1,3}(\.\d{1,3}){3}$/.test(v)) { toast('请填写合法 IPv4', 'error'); return }
    setSaving(true)
    try {
      const body = { backend_ip: v }
      // Auto-enable CF when target is a domain so one-click works after first bind.
      if (looksDomain(node.host) && !node.cf_sync) body.cf_sync = true
      const res = await api.post(`/node-repo/${node.id}/backend-ip`, body)
      const n = res?.updated || peers.length
      toast(n > 1 ? `已更新 ${n} 条同机器落地` : 'IP 已更新')
      notifyCF?.(res?.cf_sync)
      onDone()
    } catch (err) { toast(err.message, 'error') }
    finally { setSaving(false) }
  }
  return (
    <Modal open onClose={onClose} title={`改 IP · ${machineName(peers)}`}>
      <form onSubmit={submit} className="space-y-4">
        <div className="text-[13px] text-ink-soft">
          {peers.length > 1 ? (
            <>
              同一台机器共 {peers.length} 个协议，会一起改：
              <div className="mt-1.5 space-y-0.5 font-mono text-[12.5px] text-ink">
                {peers.map(p => <div key={p.id}>{p.protocol || '—'} · {p.host}:{p.port}</div>)}
              </div>
            </>
          ) : (
            <>目标 <span className="font-mono font-semibold text-ink">{node.host}:{node.port}</span></>
          )}
          <div className="text-[12px] text-ink-mut mt-1">只改当前落地 IP 并推送到 CF；域名与用户规则不变。</div>
        </div>
        <div>
          <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">当前 IPv4</label>
          <input className="input-field font-mono" value={ip} onChange={e => setIP(e.target.value)}
            placeholder="例如 68.252.208.113" autoFocus />
        </div>
        <div className="flex gap-2 justify-end pt-1">
          <button type="button" onClick={onClose} className="btn-secondary">取消</button>
          <button type="submit" disabled={saving} className="btn-primary">{saving ? '保存中…' : '保存并同步 CF'}</button>
        </div>
      </form>
    </Modal>
  )
}

const REPO_PROTOCOLS = [
  { value: '', label: '其他 / 粘贴 URI 自动识别' },
  { value: 'socks5', label: 'SOCKS5' },
  { value: 'naive', label: 'Naive' },
  { value: 'mieru', label: 'Mieru' },
  { value: 'vless', label: 'VLESS' },
  { value: 'vmess', label: 'VMess' },
  { value: 'trojan', label: 'Trojan' },
  { value: 'ss', label: 'Shadowsocks' },
  { value: 'hysteria2', label: 'Hysteria2' },
  { value: 'tuic', label: 'TUIC' },
  { value: 'snell', label: 'Snell' },
]

function credsFromURI(uri) {
  const parsed = tryParseURI(uri) || tryParseNaiveHTTPS(uri)
  const creds = extractUserPass(uri)
  return { parsed, username: creds.username, password: creds.password }
}

function NodeRepoForm({ node, folders = [], onClose, onDone }) {
  const isEdit = !!node
  const initialCreds = credsFromURI(node?.uri || '')
  const [form, setForm] = useState({
    name: node?.name || '',
    protocol: node?.protocol || '',
    host: node?.host || '',
    port: node?.port || '',
    uri: node?.uri || '',
    username: initialCreds.username,
    password: initialCreds.password,
    remark: node?.remark || '',
    group_id: node?.group_id > 0 ? String(node.group_id) : '0',
    expires_at: node?.expires_at > 0 ? fmtDateInput(node.expires_at) : '',
    backend_ip: node?.backend_ip || '',
    cf_sync: !!node?.cf_sync,
    cf_zone_id: node?.cf_zone_id || '',
    cf_record_name: node?.cf_record_name || '',
  })
  const [submitting, setSubmitting] = useState(false)
  const [cfPulling, setCfPulling] = useState(false)
  const toast = useToast()

  const set = (k, v) => setForm(f => ({ ...f, [k]: v }))
  const authForm = isAuthFormProtocol(form.protocol)
  const syncExpiry = async () => {
    const ts = form.expires_at ? unixFromDateInput(form.expires_at) : 0
    if (form.expires_at && !ts) { toast('日期无效', 'error'); return }
    setSubmitting(true)
    try {
      const d = await api.post(`/node-repo/${node.id}/sync-expiry`, { expires_at: ts })
      toast((d?.users || 0) > 0 ? `已同步给 ${d.users} 个用户` : '没有已分配用户')
    } catch (err) { toast(err.message, 'error') }
    finally { setSubmitting(false) }
  }

  const applyParsed = (parsed, extras = {}) => {
    if (!parsed) return
    setForm(f => ({
      ...f,
      protocol: parsed.protocol || f.protocol,
      host: parsed.host || f.host,
      port: parsed.port || f.port,
      backend_ip: (!f.backend_ip && parsed.host && /^\d+\.\d+\.\d+\.\d+$/.test(parsed.host))
        ? parsed.host
        : f.backend_ip,
      name: !f.name.trim() && parsed.name ? parsed.name : f.name,
      ...extras,
    }))
    toast(`已识别 ${parsed.protocol} 节点：${parsed.host}:${parsed.port}`)
  }

  // Auto-parse URI: when user pastes a proxy URI into the URI field,
  // extract protocol, host, port, name, and socks5/naive credentials.
  const handleURIBlur = () => {
    const uri = form.uri.trim()
    if (!uri || !uri.includes('://')) return
    const parsed = tryParseURI(uri)
    if (parsed) {
      const creds = extractUserPass(uri)
      applyParsed(parsed, isAuthFormProtocol(parsed.protocol) ? creds : {})
      return
    }
    const naive = tryParseNaiveHTTPS(uri)
    if (naive) {
      applyParsed(naive, { username: naive.username, password: naive.password })
    }
  }

  const pullFromCF = async () => {
    const host = form.host.trim()
    const recordName = form.cf_record_name.trim()
    const backendIP = form.backend_ip.trim()
    const looksIP = (s) => /^\d{1,3}(\.\d{1,3}){3}$/.test(s)
    const ip = looksIP(backendIP) ? backendIP : (looksIP(host) ? host : '')
    if (!ip && !recordName && !host) { toast('请先填写当前 IP、目标地址或记录名', 'error'); return }
    setCfPulling(true)
    try {
      const d = await api.post('/node-repo/cf-lookup', {
        host,
        backend_ip: backendIP,
        ip,
        cf_zone_id: form.cf_zone_id,
        cf_record_name: recordName,
      })
      setForm(f => {
        const next = {
          ...f,
          backend_ip: d?.ip || f.backend_ip,
          cf_record_name: d?.record || f.cf_record_name,
          cf_zone_id: d?.zone_id || f.cf_zone_id,
          cf_sync: true,
        }
        if (next.uri) {
          next.uri = rewriteRepoShareURI(next.uri, {
            name: next.name, host: next.host, recordName: next.cf_record_name, port: next.port,
          })
        }
        return next
      })
      toast(d.message || (d?.record ? `已同步记录名 ${d.record}` : `已从 Cloudflare 拉取 ${d?.ip || ''}`))
    } catch (err) {
      toast(err.message, 'error')
    } finally {
      setCfPulling(false)
    }
  }

  const submit = async (e) => {
    e.preventDefault()
    if (!form.name.trim() || !form.host.trim() || !form.port) { toast('名称、地址、端口不能为空', 'error'); return }
    if (form.cf_sync && !form.backend_ip.trim()) { toast('开启 CF 同步时须填写当前 IPv4', 'error'); return }
    const looksIP = (s) => /^\d{1,3}(\.\d{1,3}){3}$/.test(s) || (s.includes(':') && !/[a-zA-Z]/.test(s))
    if (form.cf_sync && looksIP(form.host.trim()) && !form.cf_record_name.trim()) {
      toast('目标地址是 IP 时，请填写记录名（要同步的域名）', 'error')
      return
    }
    setSubmitting(true)
    try {
      const gid = Number(form.group_id) || 0
      const protocol = form.protocol.trim()
      let uri = form.uri.trim()
      if (isAuthFormProtocol(protocol)) {
        uri = buildSimpleAuthURI({
          protocol,
          host: repoShareHost(form.host.trim(), form.cf_record_name.trim()) || form.host.trim(),
          port: form.port,
          username: form.username,
          password: form.password,
          name: form.name.trim(),
        }) || uri
      } else {
        uri = rewriteRepoShareURI(uri, {
          name: form.name.trim(),
          host: form.host.trim(),
          recordName: form.cf_record_name.trim(),
          port: form.port,
        }) || uri
      }
      const body = {
        name: form.name.trim(),
        protocol,
        host: form.host.trim(),
        port: Number(form.port),
        uri,
        remark: form.remark.trim(),
        group_id: gid,
        group_name: '',
        expires_at: form.expires_at ? unixFromDateInput(form.expires_at) : 0,
        backend_ip: form.backend_ip.trim(),
        cf_sync: !!form.cf_sync,
        cf_zone_id: form.cf_zone_id.trim(),
        cf_record_name: form.cf_record_name.trim(),
      }
      let cf
      if (isEdit) {
        const res = await api.patch(`/node-repo/${node.id}`, body)
        cf = res?.cf_sync
        toast('已更新')
      } else {
        const res = await api.post('/node-repo', body)
        cf = res?.cf_sync
        toast('已添加')
      }
      if (cf?.attempted) {
        if (cf.ok) toast(`CF：${cf.message || '已同步'} ${cf.record || ''} → ${cf.ip || ''}`.trim())
        else toast(`CF 同步失败：${cf.message || '未知错误'}`, 'error')
      }
      onDone()
    } catch (err) {
      toast(err.message, 'error')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Modal open onClose={onClose} title={isEdit ? '编辑节点' : '添加节点'} wide>
      <form onSubmit={submit} className="space-y-4">
          <div>
            <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">URI <span className="text-ink-mut font-normal text-xs">(粘贴后自动识别)</span></label>
            <input className="input-field font-mono text-xs" value={form.uri} onChange={e => set('uri', e.target.value)} onBlur={handleURIBlur} placeholder="粘贴代理 URI，或选 SOCKS5 / Naive / Mieru 只填 IP 端口账号密码" />
          </div>
          <div>
            <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">名称</label>
            <input className="input-field" value={form.name} onChange={e => set('name', e.target.value)} placeholder="自定义节点名称" autoFocus />
          </div>
          <div>
            <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">分组</label>
            <select className="input-field" value={form.group_id} onChange={e => set('group_id', e.target.value)}>
              <option value="0">未分组</option>
              {folders.map(f => <option key={f.id} value={String(f.id)}>{f.name}</option>)}
            </select>
          </div>
          <div>
            <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">协议</label>
            <select className="input-field" value={form.protocol} onChange={e => set('protocol', e.target.value)}>
              {REPO_PROTOCOLS.map(p => <option key={p.value || 'other'} value={p.value}>{p.label}</option>)}
              {form.protocol && !REPO_PROTOCOLS.some(p => p.value === form.protocol) && (
                <option value={form.protocol}>{form.protocol}</option>
              )}
            </select>
          </div>
          {authForm && (
            <div className="rounded-xl border border-line-soft bg-raised/40 p-3 space-y-3">
              <div>
                <div className="text-[13px] font-bold text-ink">账号密码</div>
                <div className="text-[11px] text-ink-mut">
                  {form.protocol === 'naive'
                    ? '只需填 IP、端口、账号、密码；保存时自动生成 naive+https:// 分享链接。裸 https:// 订阅地址不会当节点入库。'
                    : form.protocol === 'mieru'
                    ? '只需填 IP、端口、账号、密码；保存时自动生成官方 mierus:// 分享链接（端口写在查询参数里）。转发只用第一个端口。'
                    : '只需填 IP、端口、账号、密码；保存时自动生成 socks5:// 分享链接。转发只用 IP 和端口。'}
                </div>
              </div>
              <div className="grid grid-cols-2 gap-3">
                <div>
                  <label className="block text-[12px] font-semibold text-ink-soft mb-1">账号</label>
                  <input className="input-field font-mono text-sm" value={form.username} onChange={e => set('username', e.target.value)} placeholder="用户名" autoComplete="off" />
                </div>
                <div>
                  <label className="block text-[12px] font-semibold text-ink-soft mb-1">密码</label>
                  <input className="input-field font-mono text-sm" type="password" value={form.password} onChange={e => set('password', e.target.value)} placeholder="密码" autoComplete="new-password" />
                </div>
              </div>
            </div>
          )}
          <div className="pt-1 border-t border-line-soft">
            <div className="text-[12px] font-bold text-ink-soft tracking-wide mb-2">转发目标</div>
          </div>
          <div className="grid grid-cols-2 gap-4">
            <div>
              <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">{authForm ? 'IP / 地址' : '目标地址'}</label>
              <input className="input-field font-mono" value={form.host} onChange={e => set('host', e.target.value)} placeholder={authForm ? '落地 IP 或域名' : '域名（推荐）或 IP'} />
              <p className="text-[11px] text-ink-mut mt-1 m-0">规则认这个地址；填域名后换 IP 用户不用改链接</p>
            </div>
            <div>
              <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">端口</label>
              <input className="input-field font-mono" type="number" min="1" max="65535" value={form.port} onChange={e => set('port', e.target.value)} placeholder="端口" />
            </div>
          </div>
          {form.uri && form.cf_record_name && !form.uri.includes(form.cf_record_name) && /@\d+\.\d+\.\d+\.\d+/.test(form.uri) && (
            <p className="text-[11px] text-amber-700 dark:text-amber-300 m-0 -mt-1">
              保存或复制时会把 URI 换成记录名和当前名称；规则仍走上方目标地址。
            </p>
          )}

          <div className="rounded-xl border border-line-soft bg-raised/40 p-3 space-y-3">
            <div className="flex items-center justify-between gap-2">
              <div>
                <div className="text-[13px] font-bold text-ink">Cloudflare DNS</div>
                <div className="text-[11px] text-ink-mut">可选。根据当前 IP 从 CF 同步域名到记录名，或保存时把 IP 写回去（灰云）。</div>
              </div>
              <div className="flex items-center gap-2 shrink-0">
                <button type="button" disabled={cfPulling} onClick={pullFromCF}
                  className="h-7 px-2.5 rounded-lg text-[12px] font-semibold border border-line bg-surface text-ink-soft hover:bg-raised hover:text-ink disabled:opacity-50">
                  {cfPulling ? '同步中…' : '从 CF 同步'}
                </button>
              <button type="button" role="switch" aria-checked={form.cf_sync}
                className={`relative inline-flex h-6 w-11 items-center rounded-full transition-colors shrink-0 ${form.cf_sync ? 'bg-[color:var(--brand-from)]' : 'bg-gray-500'}`}
                onClick={() => set('cf_sync', !form.cf_sync)}>
                <span className={`inline-block h-4 w-4 transform rounded-full bg-white transition-transform ${form.cf_sync ? 'translate-x-6' : 'translate-x-1'}`} />
              </button>
              </div>
            </div>
            <div className="grid grid-cols-2 gap-3">
              <div className="col-span-2 sm:col-span-1">
                <label className="block text-[12px] font-semibold text-ink-soft mb-1">当前 IP {form.cf_sync && <span className="text-red-500">*</span>}</label>
                <input className="input-field font-mono text-sm" value={form.backend_ip} onChange={e => set('backend_ip', e.target.value)} placeholder="要写入 A 记录的 IPv4" />
              </div>
              <div className="col-span-2 sm:col-span-1">
                <label className="block text-[12px] font-semibold text-ink-soft mb-1">
                  记录名 {(/^\d{1,3}(\.\d{1,3}){3}$/.test(form.host.trim()) || form.cf_sync) ? <span className="text-red-500">*</span> : <span className="text-ink-mut font-normal">(可选)</span>}
                </label>
                <input className="input-field font-mono text-sm" value={form.cf_record_name} onChange={e => set('cf_record_name', e.target.value)} placeholder="例 node.example.com" />
              </div>
            </div>
            {isEdit && node?.cf_last_sync_at > 0 && (
              <div className="text-[11px] text-ink-mut">
                上次同步：{new Date(node.cf_last_sync_at * 1000).toLocaleString('zh-CN')}
                {node.cf_last_ip ? ` · ${node.cf_last_ip}` : ''}
                {node.cf_last_error ? ` · 错误：${node.cf_last_error}` : ' · 成功'}
              </div>
            )}
            {isEdit && node?.cf_last_error && !node?.cf_last_sync_at && (
              <div className="text-[11px] text-red-600">上次失败：{node.cf_last_error}</div>
            )}
          </div>

          <div className="pt-1 border-t border-line-soft">
            <div className="text-[12px] font-bold text-ink-soft tracking-wide mb-2">管理</div>
          </div>
          <div>
            <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">备注 <span className="text-ink-mut font-normal text-xs">(可选)</span></label>
            <input className="input-field" value={form.remark} onChange={e => set('remark', e.target.value)} placeholder="备注" />
          </div>
          <div>
            <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">到期时间 <span className="text-ink-mut font-normal text-xs">(可选，留空永不过期。只作为新分配的默认值)</span></label>
            <DateInput
              value={form.expires_at}
              onChange={v => set('expires_at', v)}
              className="w-full"
              placeholder="留空永不过期"
            />
            {isEdit && (node.user_count || 0) > 0 && (
              <button type="button" onClick={syncExpiry} disabled={submitting}
                className="btn-secondary text-xs mt-2">
                同步到期给已分配用户
              </button>
            )}
          </div>
          {isEdit && node.created_at > 0 && (
            <p className="text-[12px] text-ink-mut m-0">创建时间：{new Date(node.created_at * 1000).toLocaleString('zh-CN')}</p>
          )}
          <div className="flex gap-2 justify-end pt-2">
            <button type="button" onClick={onClose} className="btn-secondary">取消</button>
            <button type="submit" disabled={submitting} className="btn-primary">{submitting ? '保存中…' : '保存'}</button>
          </div>
        </form>
    </Modal>
  )
}

function DeleteRepoModal({ entries, onClose, onConfirm }) {
  const used = entries.filter(n => (n.user_count || 0) > 0)
  const people = used.reduce((sum, n) => sum + (n.user_count || 0), 0)
  return (
    <Modal open onClose={onClose} title="删除落地">
      <div className="space-y-3 text-[13px] text-ink-soft">
        {used.length > 0 ? (
          <>
            <p>选中 {entries.length} 条，其中 {used.length} 条正在被使用（{people} 人次）。</p>
            <p>只从仓库删除：用户的线继续跑。</p>
            <p>连规则一起停：这些用户对应的规则会被停用，转发会停。用户以后可以在订阅页重新启用。</p>
          </>
        ) : (
          <p>确认删除选中的 {entries.length} 条？仓库里没有人在用这些落地。</p>
        )}
        <div className="flex gap-2 justify-end flex-wrap pt-1">
          <button type="button" onClick={onClose} className="btn-secondary">取消</button>
          {used.length > 0 ? (
            <>
              <button type="button" onClick={() => onConfirm(false)} className="btn-secondary">只从仓库删除</button>
              <button type="button" onClick={() => onConfirm(true)} className="btn-danger">连规则一起停</button>
            </>
          ) : (
            <button type="button" onClick={() => onConfirm(false)} className="btn-danger">删除</button>
          )}
        </div>
      </div>
    </Modal>
  )
}

function AssignUsersModal({ nodeIds, onClose, onDone }) {
  const [users, setUsers] = useState([])
  const [selected, setSelected] = useState(new Set())
  const [q, setQ] = useState('')
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const toast = useToast()
  useEffect(() => {
    api.get('/users').then(d => setUsers((d?.users || []).filter(u => u.role === 'user')))
      .catch(err => toast(err.message, 'error'))
      .finally(() => setLoading(false))
  }, [])
  const shown = users.filter(u => !q.trim() || (u.username || '').toLowerCase().includes(q.trim().toLowerCase()))
  const toggle = (id) => setSelected(s => {
    const next = new Set(s)
    if (next.has(id)) next.delete(id); else next.add(id)
    return next
  })
  const submit = async () => {
    if (selected.size === 0) { toast('请选择用户', 'error'); return }
    setSaving(true)
    try {
      const d = await api.post('/node-repo/assign', { node_ids: nodeIds, user_ids: [...selected] })
      toast(`已分配给 ${d?.users ?? selected.size} 个用户`)
      onDone()
    } catch (err) { toast(err.message, 'error') }
    finally { setSaving(false) }
  }
  return (
    <Modal open onClose={onClose} title={`分配 ${nodeIds.length} 个落地`} wide>
      <div className="space-y-3">
        <p className="text-[13px] text-ink-soft">追加到用户已有的落地里，不会清掉他们原来的订阅和链接。</p>
        <SearchInput value={q} onChange={setQ} placeholder="搜索用户名…" />
        <div className="max-h-[46vh] overflow-y-auto border border-line rounded-xl">
          {loading ? <div className="py-8 text-center text-ink-mut text-sm">加载中…</div>
            : shown.length === 0 ? <div className="py-8 text-center text-ink-mut text-sm">没有可分配的用户</div>
            : shown.map(u => (
              <label key={u.id} className="flex items-center gap-2 px-3 py-2 border-b border-line-soft last:border-0 text-[13px]">
                <input type="checkbox" checked={selected.has(u.id)} onChange={() => toggle(u.id)} />
                <span className="font-semibold">{u.username}</span>
                {u.disabled && <Badge color="red">已停用</Badge>}
              </label>
            ))}
        </div>
        <div className="flex gap-2 justify-end">
          <button type="button" onClick={onClose} className="btn-secondary">取消</button>
          <button type="button" disabled={saving || selected.size === 0} onClick={submit} className="btn-primary">
            {saving ? '分配中…' : `分配给 ${selected.size} 个用户`}
          </button>
        </div>
      </div>
    </Modal>
  )
}

function BulkImportForm({ folders = [], onClose, onDone }) {
  const [text, setText] = useState('')
  const [groupId, setGroupId] = useState('0')
  const [submitting, setSubmitting] = useState(false)
  const toast = useToast()

  const submit = async (e) => {
    e.preventDefault()
    const lines = text.split('\n').map(l => l.trim()).filter(Boolean)
    if (lines.length === 0) { toast('请输入至少一条 URI', 'error'); return }
    const { nodes, skipped } = parseURIsWithStats(lines.join('\n'))
    if (nodes.length === 0) { toast('未能解析出任何有效节点', 'error'); return }
    if (skipped > 0) toast(`已跳过 ${skipped} 条无法解析的行`, 'error')
    setSubmitting(true)
    try {
      const gid = Number(groupId) || 0
      const d = await api.post('/node-repo/batch-import', {
        group_id: gid,
        nodes: nodes.map(n => ({
          name: n.name || '(未命名)',
          protocol: n.protocol || '',
          host: n.host,
          port: n.port,
          uri: n.uri || '',
        })),
      })
      const created = d?.created ?? 0
      const updated = d?.updated ?? 0
      toast(updated > 0 ? `新导入 ${created} 个，更新 ${updated} 个` : `成功导入 ${created} 个节点`)
      onDone()
    } catch (err) {
      toast(err.message, 'error')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Modal open onClose={onClose} title="批量导入节点" wide>
      <form onSubmit={submit} className="space-y-4">
          <div>
            <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">节点 URI（每行一条）</label>
            <textarea className="input-field font-mono text-xs" value={text} onChange={e => setText(e.target.value)}
              placeholder={'ss://…\nvmess://…\ntrojan://…\nvless://…\nsocks5://user:pass@ip:port\nnaive+https://user:pass@ip:port\nmierus://user:pass@ip?profile=default&port=8964&protocol=TCP'} rows={16} style={{ resize: 'vertical', minHeight: 300 }} autoFocus />
          </div>
          <div>
            <label className="block text-[13px] font-semibold text-ink-soft mb-1.5">导入到分组</label>
            <select className="input-field" value={groupId} onChange={e => setGroupId(e.target.value)}>
              <option value="0">未分组</option>
              {folders.map(f => <option key={f.id} value={String(f.id)}>{f.name}</option>)}
            </select>
          </div>
          <div className="flex gap-2 justify-end pt-2">
            <button type="button" onClick={onClose} className="btn-secondary">取消</button>
            <button type="submit" disabled={submitting} className="btn-primary">{submitting ? '导入中…' : '导入'}</button>
          </div>
        </form>
    </Modal>
  )
}
