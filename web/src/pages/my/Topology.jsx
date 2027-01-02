import { useEffect, useState } from 'react'
import { Link, Navigate } from 'react-router-dom'
import { Layout } from '../../components/Layout'
import { UserPortalHead } from '../../components/UserPortalHead'
import TopologyView from '../../components/TopologyView'
import { api } from '../../lib/api'

// User-side topology: only the user's own chains and line groups (the API
// enforces ownership; this page just renders what it is given). When the
// admin turns user topology off (user_topology_enabled=0), the portal entry
// disappears and this route bounces back to /my; the API refuses as well.
export default function MyTopology() {
  const [allowed, setAllowed] = useState(null)
  const [checkFailed, setCheckFailed] = useState(false)
  useEffect(() => {
    let live = true
    api.get('/my/subscribe')
      .then(d => { if (live) { setAllowed(d?.user_topology_enabled !== false); setCheckFailed(false) } })
      // Fail closed: if the switch cannot be confirmed, do not render the
      // page on a guess — show an unavailable notice instead.
      .catch(() => { if (live) { setAllowed(false); setCheckFailed(true) } })
    return () => { live = false }
  }, [])
  if (allowed === false && !checkFailed) return <Navigate to="/my" replace />
  return (
    <Layout>
      <div className="sub-page">
        <UserPortalHead title="网络拓扑" />
        <div className="mb-3">
          <Link to="/my" className="text-[13px] text-ink-mut hover:text-ink-soft">← 返回我的订阅</Link>
        </div>
        {checkFailed ? (
          <div className="text-sm text-ink-mut py-8 text-center">暂时无法确认拓扑功能状态，请稍后刷新重试。</div>
        ) : (
          <TopologyView admin={false} />
        )}
      </div>
    </Layout>
  )
}
