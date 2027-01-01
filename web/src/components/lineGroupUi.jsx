import { useState } from 'react'
import { Badge } from './ui'

// Shared line-group display vocabulary. Grades and score semantics come
// from the panel's segment sampling (design §4): a score is a trend grade
// from segment probes, never a promise about a single connection.

export const GRADE_META = {
  smooth: { label: '顺畅', color: 'green' },
  normal: { label: '一般', color: 'blue' },
  congested: { label: '拥挤', color: 'amber' },
  down: { label: '不通', color: 'red' },
  unknown: { label: '未测', color: 'gray' },
}

export function gradeMeta(grade) {
  return GRADE_META[grade] || GRADE_META.unknown
}

// ScoreChip renders one candidate's score exactly as the backend labels it:
// 未测 when never sampled, otherwise "NN 分" plus 粗评 when the chain
// contains unmeasured segments.
export function ScoreChip({ score, grade, coarse }) {
  if (score === null || score === undefined) {
    return <Badge color="gray">未测</Badge>
  }
  const meta = gradeMeta(grade)
  return (
    <span className="inline-flex items-center gap-1.5">
      <Badge color={meta.color}>{meta.label} {score} 分</Badge>
      {coarse
        ? <Badge color="gray" title="含未部署段，只能被硬切换或手动选中">粗评</Badge>
        : <Badge color="gray" title="全部段均已实测">实测</Badge>}
    </span>
  )
}

export const REASON_META = {
  hard_fail: { label: '硬故障', color: 'red' },
  quality: { label: '质量', color: 'amber' },
  manual: { label: '手动', color: 'blue' },
  rollback: { label: '回滚', color: 'violet' },
}

export const RESULT_META = {
  applied: { label: '已生效', color: 'green' },
  degraded: { label: '降级生效', color: 'amber' },
  failed_rolled_back: { label: '失败已回滚', color: 'red' },
  pending: { label: '执行中', color: 'gray' },
}

export function fmtClock(unix) {
  if (!unix) return '--'
  const d = new Date(unix * 1000)
  const today = new Date()
  const sameDay = d.getFullYear() === today.getFullYear() && d.getMonth() === today.getMonth() && d.getDate() === today.getDate()
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  if (sameDay) return `今天 ${hh}:${mm}`
  return `${d.getMonth() + 1}月${d.getDate()}日 ${hh}:${mm}`
}

export function fmtDateTime(unix) {
  if (!unix) return '--'
  const d = new Date(unix * 1000)
  const p = (n) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

// ViaPathEditor edits one candidate's ordered via list. Entry and exit are
// fixed by the rule; the editor only picks the middle hops. An empty list
// is the direct candidate （入口直达出口）.
export function ViaPathEditor({ value, onChange, nodes, entryNodeId }) {
  const [pick, setPick] = useState('')
  const byId = new Map((nodes || []).map(n => [n.id, n]))
  const used = new Set(value)
  const options = (nodes || []).filter(n =>
    n.id !== entryNodeId && !used.has(n.id) && !n.disabled && n.node_type !== 'self')
  const add = () => {
    const id = parseInt(pick, 10)
    if (!id) return
    onChange([...value, id])
    setPick('')
  }
  return (
    <div>
      <div className="flex items-center gap-1.5 flex-wrap text-[13px]">
        <span className="px-2 py-1 rounded-md bg-raised border border-line-soft text-ink-soft">入口</span>
        {value.map((id, i) => (
          <span key={`${id}-${i}`} className="inline-flex items-center gap-1">
            <span className="text-ink-mut">→</span>
            <span className="px-2 py-1 rounded-md bg-raised border border-line-soft text-ink">
              {byId.get(id)?.name || `#${id}`}
            </span>
          </span>
        ))}
        <span className="text-ink-mut">→</span>
        <span className="px-2 py-1 rounded-md bg-raised border border-line-soft text-ink-soft">出口</span>
        {value.length === 0 && <span className="text-ink-mut text-xs">（直连候选）</span>}
      </div>
      <div className="flex items-center gap-2 mt-2 flex-wrap">
        <select className="input-field !w-auto text-[13px]" value={pick} onChange={e => setPick(e.target.value)}>
          <option value="">选择中转节点…</option>
          {options.map(n => (
            <option key={n.id} value={n.id}>{n.name}{n.online === false ? '（离线）' : ''}</option>
          ))}
        </select>
        <button type="button" className="btn-secondary text-xs" onClick={add} disabled={!pick}>添加一跳</button>
        {value.length > 0 && (
          <button type="button" className="btn-secondary text-xs"
            onClick={() => onChange(value.slice(0, -1))}>删上一跳</button>
        )}
        {value.length > 0 && (
          <button type="button" className="btn-secondary text-xs" onClick={() => onChange([])}>清空（直连）</button>
        )}
      </div>
    </div>
  )
}
