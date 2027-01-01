import { Layout } from '../components/Layout'
import { TopbarTitle } from '../components/page'
import TopologyView from '../components/TopologyView'

export default function Topology() {
  return (
    <Layout>
      <TopbarTitle title="网络拓扑" />
      <TopologyView admin />
    </Layout>
  )
}
