import { useEffect, useMemo, useState } from 'react'
import { api } from '../lib/api'
import { Modal, Loading } from './ui'
import { gradeMeta } from './lineGroupUi'

// Segment latency trend: 5-minute sampling buckets (seg_quality_hist) for
// one segment, latency line + failure-rate bars, with current / average /
// max readouts. Caliber is stated on the face of the chart: these are
// segment-level sampling trends, NOT whole-chain live measurements, and a
// segment with no history says so instead of drawing an invented curve.
export default function SegTrendModal({ admin, segs, initial, onClose }) {
  const [idx, setIdx] = useState(initial || 0)
  const [hours, setHours] = useState(48)
  const [data, setData] = useState(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(true)

  const seg = segs && segs.length > 0 ? segs[Math.min(idx, segs.length - 1)] : null

  useEffect(() => {
    if (!seg) return
    let live = true
    setLoading(true)
    const qs = new URLSearchParams({
      from: String(seg.from),
      to: String(seg.to),
      target: seg.target || '',
      hours: String(hours),
    })
    api.get(`${admin ? '/topology/segment-history' : '/my/topology/segment-history'}?${qs}`)
      .then(d => { if (live) { setData(d); setError('') } })
      .catch(e => { if (live) setError(e.message || '加载失败') })
      .finally(() => { if (live) setLoading(false) })
    return () => { live = false }
  }, [admin, seg, hours])

  const chart = useMemo(() => {
    const buckets = data?.buckets || []
    const W = 660, H = 210, PL = 44, PR = 10, PT = 12, PB = 22
    const iw = W - PL - PR, ih = H - PT - PB
    const nowS = Math.floor(Date.now() / 1000)
    const t0 = nowS - hours * 3600, t1 = nowS
    const pts = buckets
      .filter(b => b.samples > 0 && b.fail_pct < 100)
      .map(b => ({ t: b.bucket * 300, v: b.avg_ms, fail: b.fail_pct, samples: b.samples }))
    const fails = buckets.filter(b => b.samples > 0 && b.fail_pct > 0)
    let maxV = 0
    for (const p of pts) if (p.v > maxV) maxV = p.v
    const yMax = Math.max(50, Math.ceil(maxV * 1.2 / 10) * 10)
    const X = t => PL + ((t - t0) / (t1 - t0)) * iw
    const Y = v => PT + ih - (v / yMax) * ih
    // Break the line wherever a bucket is missing or fully failed.
    const paths = []
    let cur = []
    let prevT = null
    for (const p of pts) {
      if (prevT !== null && p.t - prevT > 330) {
        if (cur.length > 1) paths.push(cur)
        cur = []
      }
      cur.push(`${X(p.t).toFixed(1)},${Y(p.v).toFixed(1)}`)
      prevT = p.t
    }
    if (cur.length > 1) paths.push(cur)
    const fmtT = t => {
      const d = new Date(t * 1000)
      const hh = String(d.getHours()).padStart(2, '0')
      const mm = String(d.getMinutes()).padStart(2, '0')
      return hours > 24 ? `${d.getMonth() + 1}/${d.getDate()} ${hh}:${mm}` : `${hh}:${mm}`
    }
    return { W, H, PL, PR, PT, PB, iw, ih, pts, fails, yMax, X, Y, paths, t0, t1, fmtT }
  }, [data, hours])

  const cur = data?.current
  const grade = cur ? gradeMeta(cur.grade) : null

  return (
    <Modal open={!!seg} onClose={onClose} title="段延迟趋势" wide>
      {!seg ? null : (
        <div>
          {segs.length > 1 && (
            <div className="flex gap-2 flex-wrap mb-3">
              {segs.map((s, i) => (
                <button key={i} onClick={() => setIdx(i)}
                  className={`px-3 py-1.5 rounded-full border-[1.5px] text-[13px] font-semibold ${i === idx ? 'border-[color:var(--brand-from)] text-[color:var(--brand-from)]' : 'border-line text-ink-soft'}`}>
                  {s.label}
                </button>
              ))}
            </div>
          )}
          <div className="flex items-center gap-2 mb-3 flex-wrap">
            <span className="text-[14px] font-semibold text-ink">{seg.label}</span>
            <span className="flex-1" />
            {[6, 48].map(h => (
              <button key={h} onClick={() => setHours(h)}
                className={`px-3 py-1 rounded-full border-[1.5px] text-[12.5px] font-semibold ${hours === h ? 'border-[color:var(--brand-from)] text-[color:var(--brand-from)]' : 'border-line text-ink-soft'}`}>
                近 {h} 小时
              </button>
            ))}
          </div>

          {loading ? <Loading /> : error ? (
            <div className="text-[13.5px] text-rose-500 py-8 text-center">{error}</div>
          ) : !data || (data.buckets || []).length === 0 ? (
            <div className="py-10 text-center">
              <div className="text-[14px] font-semibold text-ink">暂无数据</div>
              <div className="text-[13px] text-ink-mut mt-1">这一段还没有采样历史，等采样跑过几个周期后再来看。</div>
            </div>
          ) : (
            <>
              <div className="flex gap-5 flex-wrap mb-2 text-[13px]">
                <span className="text-ink-mut">当前 {cur ? <b className="text-ink">{Math.round(cur.ewma_ms)} ms</b> : <b className="text-ink">—</b>}
                  {grade && cur?.grade !== 'unknown' && <span className="ml-1.5">{grade.label}</span>}</span>
                <span className="text-ink-mut">平均 {data.avg_ms != null ? <b className="text-ink">{Math.round(data.avg_ms)} ms</b> : <b className="text-ink">—</b>}</span>
                <span className="text-ink-mut">最高 {data.max_ms != null ? <b className="text-ink">{Math.round(data.max_ms)} ms</b> : <b className="text-ink">—</b>}</span>
                <span className="flex-1" />
                <span className="text-ink-mut">红柱 = 该 5 分钟失败率</span>
              </div>
              <svg viewBox={`0 0 ${chart.W} ${chart.H}`} className="w-full h-auto block" role="img" aria-label="段延迟趋势图">
                {[0, 0.5, 1].map(f => (
                  <g key={f}>
                    <line x1={chart.PL} x2={chart.W - chart.PR} y1={chart.PT + chart.ih * f} y2={chart.PT + chart.ih * f} stroke="currentColor" opacity="0.12" />
                    <text x={chart.PL - 6} y={chart.PT + chart.ih * f + 4} textAnchor="end" fontSize="10" fill="currentColor" opacity="0.55">
                      {Math.round(chart.yMax * (1 - f))}
                    </text>
                  </g>
                ))}
                {chart.fails.map((b, i) => {
                  const x = chart.X(b.bucket * 300)
                  const h = (b.fail_pct / 100) * chart.ih
                  return <rect key={i} x={x - 2} y={chart.PT + chart.ih - h} width="4" height={h} fill="#f97066" opacity="0.45" />
                })}
                {chart.paths.map((pts, i) => (
                  <polyline key={i} points={pts.join(' ')} fill="none" stroke="#60a5fa" strokeWidth="2" strokeLinejoin="round" strokeLinecap="round" />
                ))}
                {chart.pts.length === 1 && (
                  <circle cx={chart.X(chart.pts[0].t)} cy={chart.Y(chart.pts[0].v)} r="3.5" fill="#60a5fa" />
                )}
                <text x={chart.PL} y={chart.H - 6} fontSize="10" fill="currentColor" opacity="0.55">{chart.fmtT(chart.t0)}</text>
                <text x={chart.W - chart.PR} y={chart.H - 6} textAnchor="end" fontSize="10" fill="currentColor" opacity="0.55">{chart.fmtT(chart.t1)}</text>
              </svg>
              {chart.pts.length === 0 && (
                <div className="text-[13px] text-ink-mut text-center py-2">这段时间里该段采样全部失败，没有可画的延迟曲线（看红色失败率柱）。</div>
              )}
            </>
          )}
          <div className="text-xs text-ink-mut leading-relaxed mt-3">
            口径：段延迟采样趋势，5 分钟一桶，是这一段自己的采样值，不是整链实测；与链路一览里的「逐跳即时实测」不是同一口径。失败率 = 该桶探测失败占比。
          </div>
        </div>
      )}
    </Modal>
  )
}
