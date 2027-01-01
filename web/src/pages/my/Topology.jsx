import { Link } from 'react-router-dom'
import { Layout } from '../../components/Layout'
import { UserPortalHead } from '../../components/UserPortalHead'
import TopologyView from '../../components/TopologyView'

// User-side topology: only the user's own chains and line groups (the API
// enforces ownership; this page just renders what it is given).
export default function MyTopology() {
  return (
    <Layout>
      <div className="sub-page">
        <UserPortalHead title="网络拓扑" />
        <div className="mb-3">
          <Link to="/my" className="text-[13px] text-ink-mut hover:text-ink-soft">← 返回我的订阅</Link>
        </div>
        <TopologyView admin={false} />
      </div>
    </Layout>
  )
}
