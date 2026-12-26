package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"nft/internal/db"
)

const probeTimeout = 5 * time.Second

type probeResult struct {
	OK      bool       `json:"ok"`
	Latency int        `json:"latency_ms"`
	Error   string     `json:"error,omitempty"`
	Hops    []hopProbe `json:"hops,omitempty"`
}

type hopProbe struct {
	Node    string `json:"node"`
	Target  string `json:"target"`
	Latency int    `json:"latency_ms"`
	Error   string `json:"error,omitempty"`
}

func (s *Server) probeEndpoint(w http.ResponseWriter, r *http.Request) {
	target := r.URL.Query().Get("target")
	if target == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(probeResult{Error: "missing target"})
		return
	}
	w.Header().Set("Content-Type", "application/json")

	actor := userFromCtx(r.Context())

	nodeStr := r.URL.Query().Get("node")
	if nodeStr != "" {
		nodeID, err := strconv.ParseInt(nodeStr, 10, 64)
		if err != nil {
			json.NewEncoder(w).Encode(probeResult{Error: "invalid node id"})
			return
		}
		n, err := db.GetNode(s.DB, nodeID)
		if err != nil {
			json.NewEncoder(w).Encode(probeResult{Error: "node not found"})
			return
		}
		// A non-admin may probe only through nodes they've been granted, so the
		// node can't be used as a scanning proxy against arbitrary targets.
		if actor != nil && actor.Role != "admin" {
			if _, err := db.CheckNodeAccess(s.DB, actor.ID, nodeID); err != nil {
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(probeResult{Error: "无权操作该节点"})
				return
			}
			// And only toward exits of their own rules on that node —
			// a grant alone must not turn the node into a general
			// internal-network scanner (audit A3). The agent enforces
			// the public-only segment guard as a second layer.
			if !userOwnsExitOnNode(s.DB, actor.ID, nodeID, target) {
				w.WriteHeader(http.StatusForbidden)
				json.NewEncoder(w).Encode(probeResult{Error: "只能探测自己规则的出口"})
				return
			}
		}
		if n.NodeType == "composite" {
			s.probeCompositeToTarget(w, nodeID, target)
			return
		}
		ack, err := s.Hub.SendProbe(nodeID, target)
		if err != nil {
			json.NewEncoder(w).Encode(probeResult{Error: err.Error()})
			return
		}
		json.NewEncoder(w).Encode(probeResult{OK: ack.OK, Latency: ack.Latency, Error: ack.Error})
		return
	}

	// The node-less branch makes the panel process itself dial the target — an
	// SSRF primitive into the panel's own network. The UI never uses it (it
	// always passes a node), so restrict it to admins.
	if actor == nil || actor.Role != "admin" {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(probeResult{Error: "无权操作"})
		return
	}

	start := time.Now()
	conn, err := dialPublicTarget(target)
	elapsed := time.Since(start)
	if err != nil {
		json.NewEncoder(w).Encode(probeResult{Error: err.Error()})
		return
	}
	conn.Close()
	json.NewEncoder(w).Encode(probeResult{OK: true, Latency: int(elapsed.Milliseconds())})
}

// dialPublicTarget dials a public TCP address. The panel-dial probe is an SSRF
// primitive, so loopback, private, link-local and cloud-metadata targets are
// refused before the connection is opened.
func dialPublicTarget(target string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return nil, fmt.Errorf("目标格式应为 host:port")
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, fmt.Errorf("目标端口无效")
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		resolved, rerr := net.LookupIP(host)
		if rerr != nil || len(resolved) == 0 {
			return nil, fmt.Errorf("无法解析主机")
		}
		ips = resolved
	}
	for _, ip := range ips {
		if !publicDialIP(ip) {
			return nil, fmt.Errorf("拒绝从面板探测内网或本机地址")
		}
	}
	d := &net.Dialer{Timeout: probeTimeout}
	var last error
	for _, ip := range ips {
		conn, derr := d.Dial("tcp", net.JoinHostPort(ip.String(), port))
		if derr == nil {
			return conn, nil
		}
		last = derr
	}
	if last == nil {
		last = fmt.Errorf("连接失败")
	}
	return nil, last
}

// userOwnsExitOnNode reports whether target (host:port) is the exit of
// a rule owned by userID whose chain runs on nodeID.
func userOwnsExitOnNode(d *sql.DB, userID, nodeID int64, target string) bool {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return false
	}
	rules, err := db.ListRulesByUser(d, userID)
	if err != nil {
		return false
	}
	for _, r := range rules {
		if r.ExitHost != host || r.ExitPort != port {
			continue
		}
		if r.NodeID == nodeID {
			return true
		}
		// Chain rules: any hop on this node counts.
		nodeIDs, err := db.RuleChainNodeIDs(d, []int64{r.ID})
		if err != nil {
			continue
		}
		for _, nid := range nodeIDs[r.ID] {
			if nid == nodeID {
				return true
			}
		}
	}
	return false
}

func publicDialIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return true
	}
	// 0.0.0.0/8 is "this host" on some stacks. 255.255.255.255 is broadcast.
	if ip4[0] == 0 || ip4.Equal(net.IPv4bcast) {
		return false
	}
	if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
		return false
	}
	return true
}

func (s *Server) probeCompositeToTarget(w http.ResponseWriter, compositeID int64, target string) {
	hops, err := db.ListNodeHops(s.DB, compositeID)
	if err != nil || len(hops) == 0 {
		json.NewEncoder(w).Encode(probeResult{Error: "no hops"})
		return
	}
	// Only the last child dials the real target, so it's the only leg with a
	// concrete data-plane endpoint to probe outside a rule — inter-child legs
	// have no listen port until the composite is instantiated in a rule (use the
	// rule-level chain probe for full per-hop latency). Still, report every
	// child: a dead middle child means the composite can't work, so its liveness
	// must fold into the overall result rather than being ignored while the exit
	// leg alone reports OK.
	results := make([]hopProbe, len(hops))
	allOK := true
	total := 0
	for i, h := range hops {
		n, gerr := db.GetNode(s.DB, h.HopNodeID)
		name := fmt.Sprintf("#%d", h.HopNodeID)
		if gerr == nil {
			name = n.Name
		}
		hp := hopProbe{Node: name}
		if i == len(hops)-1 {
			hp.Target = target
			ack, perr := s.Hub.SendProbe(h.HopNodeID, target)
			switch {
			case perr != nil:
				hp.Error = perr.Error()
			case !ack.OK:
				if hp.Error = ack.Error; hp.Error == "" {
					hp.Error = "不通"
				}
			default:
				hp.Latency = ack.Latency
			}
		} else if gerr != nil || n.Online != 1 || n.Disabled {
			hp.Error = "节点离线"
		}
		if hp.Error != "" {
			allOK = false
		} else {
			total += hp.Latency
		}
		results[i] = hp
	}
	json.NewEncoder(w).Encode(probeResult{OK: allOK, Latency: total, Hops: results})
}

func hopRelayHost(n *db.Node) (string, error) {
	host := strings.TrimSpace(n.RelayHost)
	if host == "" {
		host = strings.TrimSpace(n.RelayHostV6)
	}
	if host == "" {
		name := n.Name
		if name == "" {
			name = fmt.Sprintf("#%d", n.ID)
		}
		return "", fmt.Errorf("节点 %s 没有对外地址", name)
	}
	return host, nil
}

func hopRelayTarget(n *db.Node, port int) (string, error) {
	if port <= 0 || port > 65535 {
		return "", fmt.Errorf("无效端口")
	}
	host, err := hopRelayHost(n)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// probeHopEndpoint measures first-hop → next-hop TCP reachability the same way
// the data plane does: the first child's agent dials the next child's already
// deployed listen port. Connection refused / timeout both count as 不通.
// Admin-only — registered under the admin router even though the handler
// itself does not re-check role.
func (s *Server) probeHopEndpoint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if u := userFromCtx(r.Context()); u == nil || u.Role != "admin" {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(probeResult{Error: "无权操作"})
		return
	}
	fromID, err := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	if err != nil || fromID <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(probeResult{Error: "缺少起始节点"})
		return
	}
	toID, err := strconv.ParseInt(r.URL.Query().Get("to"), 10, 64)
	if err != nil || toID <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(probeResult{Error: "缺少下一跳"})
		return
	}
	if fromID == toID {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(probeResult{Error: "不能测同一节点"})
		return
	}
	from, err := db.GetNode(s.DB, fromID)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(probeResult{Error: "起始节点不存在"})
		return
	}
	to, err := db.GetNode(s.DB, toID)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(probeResult{Error: "下一跳不存在"})
		return
	}
	if from.NodeType == "composite" || to.NodeType == "composite" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(probeResult{Error: "只能测单点中继之间的延迟"})
		return
	}
	ports, err := db.ListenPortsOnNodeFromPrev(s.DB, from.ID, to.ID)
	if err != nil {
		json.NewEncoder(w).Encode(probeResult{Error: err.Error()})
		return
	}
	if len(ports) == 0 {
		json.NewEncoder(w).Encode(probeResult{Error: "这两跳之间还没有已下发的规则，无法按真实中继端口测试"})
		return
	}
	if len(ports) > 8 {
		ports = ports[:8]
	}
	maxLat := 0
	for _, p := range ports {
		target, terr := hopRelayTarget(to, p)
		if terr != nil {
			json.NewEncoder(w).Encode(probeResult{Error: terr.Error()})
			return
		}
		ack, perr := s.Hub.SendProbe(from.ID, target)
		if perr != nil {
			json.NewEncoder(w).Encode(probeResult{Error: perr.Error()})
			return
		}
		if !ack.OK {
			errMsg := ack.Error
			if errMsg == "" {
				errMsg = "不通"
			}
			json.NewEncoder(w).Encode(probeResult{Error: errMsg})
			return
		}
		if ack.Latency > maxLat {
			maxLat = ack.Latency
		}
	}
	json.NewEncoder(w).Encode(probeResult{OK: true, Latency: maxLat})
}

func (s *Server) probeChainEndpoint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// rule_id is the canonical param; rule/chain are older aliases kept working.
	ruleIDStr := r.URL.Query().Get("rule_id")
	if ruleIDStr == "" {
		ruleIDStr = r.URL.Query().Get("rule")
	}
	if ruleIDStr == "" {
		ruleIDStr = r.URL.Query().Get("chain")
	}
	ruleID, err := strconv.ParseInt(ruleIDStr, 10, 64)
	if err != nil {
		json.NewEncoder(w).Encode(probeResult{Error: "invalid rule id"})
		return
	}
	rule, err := db.GetRule(s.DB, ruleID)
	if err != nil {
		json.NewEncoder(w).Encode(probeResult{Error: "rule not found"})
		return
	}
	// A non-admin may probe only their own rule, so the per-hop node names and
	// targets of other users' rules don't leak through the chain probe.
	if u := userFromCtx(r.Context()); u != nil && u.Role != "admin" {
		if !rule.OwnerID.Valid || rule.OwnerID.Int64 != u.ID {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(probeResult{Error: "无权操作该规则"})
			return
		}
	}
	hops, err := db.ListRuleHops(s.DB, ruleID)
	if err != nil || len(hops) == 0 {
		json.NewEncoder(w).Encode(probeResult{Error: "no hops"})
		return
	}

	type probeTask struct {
		idx    int
		nodeID int64
		name   string
		target string
	}
	var tasks []probeTask
	for i, h := range hops {
		target := net.JoinHostPort(h.TargetHost, strconv.Itoa(h.TargetPort))
		nodeName := fmt.Sprintf("#%d", h.NodeID)
		if n, err := db.GetNode(s.DB, h.NodeID); err == nil {
			nodeName = n.Name
		}
		tasks = append(tasks, probeTask{idx: i, nodeID: h.NodeID, name: nodeName, target: target})
	}

	results := make([]hopProbe, len(tasks))
	var wg sync.WaitGroup
	for i, t := range tasks {
		wg.Add(1)
		go func(i int, t probeTask) {
			defer wg.Done()
			hp := hopProbe{Node: t.name, Target: t.target}
			ack, err := s.Hub.SendProbe(t.nodeID, t.target)
			if err != nil {
				hp.Error = err.Error()
			} else if !ack.OK {
				hp.Error = ack.Error
			} else {
				hp.Latency = ack.Latency
			}
			results[i] = hp
		}(i, t)
	}
	wg.Wait()

	total := 0
	allOK := true
	for i := range results {
		if results[i].Error != "" {
			allOK = false
		} else {
			total += results[i].Latency
		}
	}
	json.NewEncoder(w).Encode(probeResult{OK: allOK, Latency: total, Hops: results})
}
