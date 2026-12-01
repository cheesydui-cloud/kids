import { useState } from 'react'
import { api } from '../../lib/api'
import { fmtDateInput, toLocalDateTimeValue, unixFromDateInput } from '../../lib/fmt'
import { useToast } from '../../components/Layout'
import { DateInput } from '../../components/ui'

export default function UserConfigCard({ userId, expiresAt, maxForwards, quotaBytes, resetDays, resetDay, adminNote, billingRate, unidirectional, onDone }) {
  const [form, setForm] = useState({
    expiresAt: expiresAt ? fmtDateInput(expiresAt) : '',
    maxForwards: String(maxForwards || 0),
    quotaGB: String(Number(((quotaBytes || 0) / 1073741824).toFixed(2))),
    resetDays: String(resetDays || 0),
    resetDay: String(resetDay || 0),
    adminNote: adminNote,
    billingRate: String(billingRate ?? 1),
    unidirectional: !!unidirectional,
  })
  const [saving, setSaving] = useState(false)
  const toast = useToast()

  const set = (key) => (e) => setForm(f => ({ ...f, [key]: e.target.value }))
  const initExpiry = expiresAt ? fmtDateInput(expiresAt) : ''

  const addDays = (days) => {
    const base = form.expiresAt ? new Date(unixFromDateInput(form.expiresAt) * 1000) : new Date()
    base.setDate(base.getDate() + days)
    setForm(f => ({ ...f, expiresAt: toLocalDateTimeValue(base) }))
  }

  const submit = async (e) => {
    e.preventDefault()
    setSaving(true)
    try {
      await api.patch(`/users/${userId}/profile`, {
        expires_at: form.expiresAt || '',
        max_forwards: Math.max(0, Math.round(Number(form.maxForwards) || 0)),
        traffic_quota_gb: Math.max(0, Number(form.quotaGB) || 0),
        traffic_reset_days: Math.max(0, Math.round(Number(form.resetDays) || 0)),
        traffic_reset_day: Math.min(31, Math.max(0, Math.round(Number(form.resetDay) || 0))),
        admin_note: form.adminNote,
        billing_rate: Math.max(0, Number(form.billingRate) || 1),
        unidirectional: !!form.unidirectional,
      })
      toast('已保存')
      onDone()
    } catch (err) { toast(err.message, 'error') } finally { setSaving(false) }
  }

  return (
    <form onSubmit={submit}>
      <div className="grid grid-cols-[120px_1fr] gap-x-4 gap-y-3.5 items-center max-w-xl">
        <label className="fl">到期时间</label>
        <div>
          <DateInput value={form.expiresAt} onChange={v => setForm(f => ({ ...f, expiresAt: v }))} className="w-full" />
          <div className="flex items-center gap-1.5 mt-1.5 flex-wrap">
            {[[1,'1天'],[7,'7天'],[30,'30天'],[365,'1年']].map(([d, l]) => (
              <button key={d} type="button" onClick={() => addDays(d)}
                className="text-[11px] px-2 py-0.5 rounded-lg border-[1.5px] border-line bg-surface text-ink-soft hover:border-[color:var(--brand-from)] hover:text-[color:var(--brand-from)] hover:-translate-y-px transition-all cursor-pointer">+{l}</button>
            ))}
            {form.expiresAt !== initExpiry && (
              <button type="button" onClick={() => setForm(f => ({ ...f, expiresAt: initExpiry }))}
                className="text-[11px] px-2 py-0.5 rounded border border-line bg-surface text-ink-mut hover:text-ink-soft transition-colors cursor-pointer">还原</button>
            )}
          </div>
        </div>

        <label className="fl">规则配额</label>
        <input className="input-field font-mono" type="number" min="0" step="1" value={form.maxForwards} onChange={set('maxForwards')} title="0 = 不限" />

        <label className="fl">流量配额</label>
        <div className="flex items-center gap-1.5">
          <input className="input-field font-mono flex-1" type="number" min="0" step="0.1" value={form.quotaGB} onChange={set('quotaGB')} title="0 = 不限" />
          <span className="text-xs text-ink-mut">GB</span>
        </div>

        <label className="fl">重置周期</label>
        <div className="flex items-center gap-1.5">
          <input className="input-field font-mono flex-1" type="number" min="0" step="1" value={form.resetDays} onChange={set('resetDays')} title="0 = 永不按天数重置" />
          <span className="text-xs text-ink-mut">天</span>
        </div>

        <label className="fl">每月清零日</label>
        <div>
          <div className="flex items-center gap-1.5">
            <input className="input-field font-mono flex-1" type="number" min="0" max="31" step="1" value={form.resetDay} onChange={set('resetDay')} title="0 = 沿用上面的天数；1-28 = 每月该日；29-31 = 每月最后一天" />
            <span className="text-xs text-ink-mut">日</span>
          </div>
          <p className="mt-1.5 mb-0 text-[11px] text-ink-mut leading-relaxed">0 沿用每 N 天。1–28 是每月该日 0 点。29–31 都是每月最后一天 0 点。时间按北京时间。</p>
        </div>

        <label className="fl">计费方向</label>
        <div>
          <button type="button" onClick={() => setForm(f => ({ ...f, unidirectional: !f.unidirectional }))}
            className={`inline-flex items-center gap-1.5 px-3.5 py-[7px] rounded-[8px] text-[13px] font-semibold border-[1.5px] cursor-pointer transition-all hover:-translate-y-px ${form.unidirectional ? 'bg-surface text-[#9a6b1f] border-[#d4b07a] hover:border-[#9a6b1f]' : 'bg-surface text-[#3d6b45] border-[#7d9a7a] hover:border-[#3d6b45]'}`}>
            {form.unidirectional ? '单向计费（仅出站）' : '双向计费（出站+入站）'}
          </button>
          <p className="mt-1.5 mb-0 text-[11px] text-ink-mut leading-relaxed">单向只把出站计入配额。双向计入出站和入站。只认这个用户的开关，保存后下一笔流量就按新方向计。</p>
        </div>

        <label className="fl">计费倍率</label>
        <div className="flex items-center gap-1.5">
          <input className="input-field font-mono flex-1" type="number" min="0" step="0.1" value={form.billingRate} onChange={set('billingRate')} title="已用量按 ×N 计入配额" />
          <span className="text-xs text-ink-mut">×</span>
        </div>

        <label className="fl">管理备注</label>
        <input className="input-field" value={form.adminNote} onChange={set('adminNote')} placeholder="管理备注" />
      </div>
      <button type="submit" disabled={saving} className="btn-primary text-xs mt-4">{saving ? '保存中…' : '保存'}</button>
    </form>
  )
}