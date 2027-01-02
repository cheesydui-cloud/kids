import { Fragment, useEffect, useState } from 'react'
import { Link } from 'react-router-dom'
import { api } from '../lib/api'
import { fmtBytes } from '../lib/fmt'
import { Layout } from '../components/Layout'
import { Loading, Empty, Badge } from '../components/ui'
import { PageHeader, Panel, TableScroll } from '../components/page'
import { useIsMobile } from '../lib/useIsMobile'

// 流量对账（管理员只读）：三本账并排 —— 节点物理量（每跳都记）、该节点作
// 末跳的计费量（账本 billed）、未归属量（按原因展开）。差额由跳数分布
// 解释。本页不改任何计费/入账逻辑，用户侧不可见。
export default function Reconcile() {
  const isMobile = useIsMobile()
  const [period, setPeriod] = useState('today')
  const [from, setFrom] = useState('')
  const [to, setTo] = useState('')
  const [data, setData] = useState(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(true)
  const [openNode, setOpenNode] = useState(null)

  const load = (p, f, t) => {
    setLoading(true)
    setError('')
    let path = `/reconcile?period=${p}`
    if (p === 'custom') path += `&from=${f}&to=${t}`
    api.get(path).then(setData).catch(e => setError(e?.message || '加载失败')).finally(() => setLoading(false))
  }
  useEffect(() => { load('today') }, [])

  const pick = (p) => {
    setPeriod(p)
    if (p !== 'custom') load(p)
  }
  const applyCustom = () => { if (from && to) load('custom', from, to) }

  const rows = data?.rows || []
  return (
    <Layout>
      <PageHeader title="流量对账" desc="节点物理量 / 末跳计费量 / 未归属量三本账并排（只读，不改计费）" />
      <div className="flex items-center gap-2 flex-wrap mb-4">
        {[['today', '今日'], ['month', '本月'], ['custom', '自定义']].map(([v, label]) => (
          <button key={v} onClick={() => pick(v)}
            className={`px-3.5 py-1.5 rounded-full text-[13px] border ${period === v ? 'bg-[color:var(--brand-from)] text-white border-transparent' : 'border-line text-ink-soft bg-surface'}`}>{label}</button>
        ))}
        {period === 'custom' && (
          <span className="inline-flex items-center gap-2">
            <input type="date" className="input-field w-[150px]" value={from} onChange={e => setFrom(e.target.value)} />
            <span className="text-ink-mut">至</span>
            <input type="date" className="input-field w-[150px]" value={to} onChange={e => setTo(e.target.value)} />
            <button className="btn-primary px-4" onClick={applyCustom}>查询</button>
          </span>
        )}
        <button className="btn-secondary text-xs ml-auto" onClick={() => api.post('/reconcile/scan-alerts', {}).then(() => load(period, from, to))}>立即扫描告警</button>
      </div>
      {data?.note && <p className="text-[12.5px] text-ink-mut mb-3">{data.note}</p>}
      {loading && !data ? <Loading /> : error ? (
        <Empty title="加载失败" desc={error}><button onClick={() => load(period, from, to)} className="btn-secondary text-xs mt-3">重试</button></Empty>
      ) : isMobile ? (
        <div className="space-y-3">
          {rows.map(r => (
            <div key={r.node_id} className="bg-surface border border-line rounded-[14px] p-4">
              <div className="flex items-center gap-2 mb-2">
                <Link to={`/nodes/${r.node_id}`} className="font-semibold link-accent hover:underline">{r.node_name}</Link>
                <UnattrBadge row={r} />
              </div>
              <ReconNumbers row={r} open={openNode === r.node_id} onToggle={() => setOpenNode(openNode === r.node_id ? null : r.node_id)} />
            </div>
          ))}
          {!rows.length && <Empty title="暂无节点" desc="" />}
        </div>
      ) : (
        <Panel>
          <TableScroll>
            <table className="tbl w-full">
              <thead><tr>
                <th>节点</th><th className="text-right">物理量</th><th className="text-right">末跳计费量</th>
                <th className="text-right">差额</th><th>跳数结构（入口/中转/末跳）</th><th>未归属量</th><th></th>
              </tr></thead>
              <tbody>
                {rows.map(r => (
                  <Fragment key={r.node_id}>
                    <tr>
                      <td><Link to={`/nodes/${r.node_id}`} className="font-semibold link-accent hover:underline">{r.node_name}</Link></td>
                      <td className="text-right font-mono text-[13px]">{fmtBytes(r.physical_bytes)}</td>
                      <td className="text-right font-mono text-[13px]">{fmtBytes(r.billed_bytes)}</td>
                      <td className="text-right font-mono text-[13px]">{fmtBytes(r.diff_bytes)}</td>
                      <td className="text-[12.5px] text-ink-soft">{r.entry_hops} / {r.relay_hops} / {r.last_hops}</td>
                      <td><UnattrBadge row={r} /></td>
                      <td><button className="btn-secondary text-xs" onClick={() => setOpenNode(openNode === r.node_id ? null : r.node_id)}>{openNode === r.node_id ? '收起' : '明细'}</button></td>
                    </tr>
                    {openNode === r.node_id && (
                      <tr><td colSpan={7}><UnattrDetail row={r} /></td></tr>
                    )}
                  </Fragment>
                ))}
                {!rows.length && <tr><td colSpan={7}><Empty title="暂无节点" desc="" /></td></tr>}
              </tbody>
            </table>
          </TableScroll>
        </Panel>
      )}
    </Layout>
  )
}

function UnattrBadge({ row }) {
  if (!row.unattributed_bytes) return <span className="text-ink-mut text-xs">0</span>
  const growing = row.last_hour_unattributed_bytes > 0
  return (
    <span className="inline-flex items-center gap-1.5">
      <span className="font-mono text-[13px]">{fmtBytes(row.unattributed_bytes)}</span>
      <Badge color={growing ? 'red' : 'amber'}>{growing ? '持续增长' : '未归属'}</Badge>
    </span>
  )
}

function UnattrDetail({ row }) {
  return (
    <div className="py-2 text-[13px] text-ink-soft space-y-1">
      {(row.reasons || []).length === 0 && <div>本时段无未归属流量。</div>}
      {(row.reasons || []).map(x => (
        <div key={x.reason} className="flex gap-3"><span className="font-mono">{x.reason}</span><span>{fmtBytes(x.bytes)}</span></div>
      ))}
      {row.first_unattributed_hour && <div>首次出现：{row.first_unattributed_hour}（小时桶，北京时间）</div>}
      <div>最近 1 小时增量：{fmtBytes(row.last_hour_unattributed_bytes || 0)}</div>
      <div className="text-ink-mut">跳数结构：作入口 {row.entry_hops} 条链、作中转 {row.relay_hops} 条、作末跳 {row.last_hops} 条 —— 物理量在每一跳都记、计费只在末跳记一次，差额主要来自非末跳的跳。</div>
    </div>
  )
}

function ReconNumbers({ row, open, onToggle }) {
  return (
    <div className="text-[13px] space-y-1">
      <div className="flex justify-between"><span className="text-ink-mut">物理量</span><span className="font-mono">{fmtBytes(row.physical_bytes)}</span></div>
      <div className="flex justify-between"><span className="text-ink-mut">末跳计费量</span><span className="font-mono">{fmtBytes(row.billed_bytes)}</span></div>
      <div className="flex justify-between"><span className="text-ink-mut">差额</span><span className="font-mono">{fmtBytes(row.diff_bytes)}</span></div>
      <div className="flex justify-between"><span className="text-ink-mut">跳数（入口/中转/末跳）</span><span>{row.entry_hops} / {row.relay_hops} / {row.last_hops}</span></div>
      <button className="btn-secondary text-xs mt-1" onClick={onToggle}>{open ? '收起明细' : '未归属明细'}</button>
      {open && <UnattrDetail row={row} />}
    </div>
  )
}
