package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"nft/internal/db"
	"nft/internal/landing"
	"nft/internal/nft"
	"nft/internal/resolver"
)

type Server struct {
	DB         *sql.DB
	Hub        *Hub
	Dispatcher *Dispatcher
	Landing    *landing.Fetcher
	// DocsDir is where uploaded doc images are stored (typically
	// <db-dir>/docs-assets). Empty disables uploads.
	DocsDir string
	// DataDir is the directory that holds panel.db, backups, and sub_token.key.
	DataDir           string
	loginLimiter      *loginLimiter
	stopExpiry        chan struct{}
	stopCycle         chan struct{}
	stopLandingSync   chan struct{}
	stopLandingExpiry chan struct{}
	stopAlerts        chan struct{}
	stopAutoswitch    chan struct{}
	// aswRuntime is the auto-switch engine's in-memory state (sample
	// windows, alert latches); created lazily by s.asw().
	aswMu        sync.Mutex
	aswRuntime   *autoswitchRuntime
	enforcerWg   sync.WaitGroup
	stopAll      chan struct{}
	stopOnce     sync.Once
	asyncWg      sync.WaitGroup
	subLatMu     sync.Mutex
	subLatCache  map[int64]subLatSnap
	dashMu       sync.Mutex
	dashBody     []byte
	dashUntil    time.Time
	presenceMu   sync.Mutex
	presenceAt   time.Time
	presenceSnap []presenceView
	// dispatchMu guards dispatchLocks. Each per-node lock serializes
	// dispatchToNode for that node: the ruleset snapshot is built and
	// pushed strictly after the previous push to the same node has
	// completed, so two concurrent mutations can never deliver a stale
	// snapshot after a newer one (audit C-1).
	dispatchMu    sync.Mutex
	dispatchLocks map[int64]*sync.Mutex
	// panelUpdateMu serializes apiStartPanelUpdate end to end (audit C-4).
	panelUpdateMu sync.Mutex
	// asyncMu/asyncStopped close the goAsync Add-vs-Stop Wait window
	// (audit C-S3): once Stop sets asyncStopped under asyncMu, goAsync
	// never Adds to asyncWg again, so Wait cannot miss a late Add.
	asyncMu      sync.Mutex
	asyncStopped bool
}

// nodeDispatchLock returns the mutex serializing dispatches to nodeID,
// creating it on first use.
func (s *Server) nodeDispatchLock(nodeID int64) *sync.Mutex {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	if s.dispatchLocks == nil {
		s.dispatchLocks = make(map[int64]*sync.Mutex)
	}
	lk, ok := s.dispatchLocks[nodeID]
	if !ok {
		lk = &sync.Mutex{}
		s.dispatchLocks[nodeID] = lk
	}
	return lk
}

func New(d *sql.DB) (*Server, error) {
	return NewWithDocsDir(d, "")
}

// NewWithDocsDir is like New but sets the directory used for doc image assets.
func NewWithDocsDir(d *sql.DB, docsDir string) (*Server, error) {
	if _, err := EnsureSelfNode(d); err != nil {
		return nil, fmt.Errorf("ensure self node: %w", err)
	}
	// Panel restart empties the in-memory WS map. Any online=1 left from the
	// previous process would show green until agents re-hello — clear them now.
	if err := db.MarkAllAgentNodesOffline(d); err != nil {
		log.Printf("server: MarkAllAgentNodesOffline: %v", err)
	}
	hub := NewHub(d)
	disp := &Dispatcher{DB: d, Hub: hub}
	dataDir := ""
	if docsDir != "" {
		dataDir = filepath.Dir(docsDir)
	}
	s := &Server{
		DB: d, Hub: hub, Dispatcher: disp, Landing: landing.NewFetcher(),
		DocsDir: docsDir, DataDir: dataDir,
		loginLimiter: newLoginLimiter(),
		stopExpiry:   make(chan struct{}), stopCycle: make(chan struct{}),
		stopLandingSync: make(chan struct{}), stopLandingExpiry: make(chan struct{}),
		stopAlerts:     make(chan struct{}),
		stopAutoswitch: make(chan struct{}),
		stopAll:        make(chan struct{}),
		subLatCache:    map[int64]subLatSnap{},
	}
	hub.OnTrafficUpdate = func(userID int64, nodeID int64) {
		s.enforcePerNodeQuota(userID, nodeID)
		s.enforceUserQuota(userID)
		s.enforceExitQuota(userID)
	}
	hub.Redispatch = s.redispatchNodes
	s.enforcerWg.Add(7)
	safeGo(func() { defer s.enforcerWg.Done(); s.expiryEnforcer() })
	safeGo(func() { defer s.enforcerWg.Done(); s.cycleResetEnforcer() })
	safeGo(func() { defer s.enforcerWg.Done(); s.landingSyncEnforcer() })
	safeGo(func() { defer s.enforcerWg.Done(); s.landingExpiryEnforcer() })
	safeGo(func() { defer s.enforcerWg.Done(); s.nodeAlertLoop() })
	safeGo(func() { defer s.enforcerWg.Done(); s.autoswitchLoop() })
	safeGo(func() { defer s.enforcerWg.Done(); s.batchALoop() })
	return s, nil
}

// reconcileNodeOnline aligns DB online flags with the live hub map and demotes
// nodes whose last_seen is older than the stale TTL (假在线). Call before any
// list/dashboard that surfaces node.online to operators.
func (s *Server) reconcileNodeOnline(nodes []*db.Node) {
	live := map[int64]bool{}
	if s.Hub != nil {
		for _, n := range nodes {
			if n == nil || n.NodeType == "self" || n.NodeType == "composite" {
				continue
			}
			if s.Hub.IsOnline(n.ID) {
				live[n.ID] = true
				if n.Online != 1 {
					n.Online = 1
					ts := time.Now().Unix()
					n.LastSeen = &ts
					_ = db.TouchNodeLastSeen(s.DB, n.ID)
				}
			} else if n.Online == 1 {
				n.Online = 0
				_ = db.MarkNodeOffline(s.DB, n.ID)
			}
		}
	}
	db.ApplyStaleOnlinePolicy(s.DB, nodes, live)
}

// expiryEnforcer periodically scans for users whose expires_at has passed
// and re-dispatches the affected nodes so their forwarding rules are
// removed from the kernel.
func (s *Server) expiryEnforcer() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopExpiry:
			return
		case <-ticker.C:
			nodes, err := db.ExpiredUserNodeIDs(s.DB)
			if err != nil {
				log.Printf("expiry: query expired-user nodes: %v", err)
				continue
			}
			for _, n := range nodes {
				if err := s.dispatchToNode(n); err != nil {
					log.Printf("expiry: re-dispatch node %d: %v", n, err)
				}
			}
		}
	}
}

// userHasAutoReset is true when the account has a monthly day or a rolling
// window. A monthly day with traffic_reset_days left at 0 still resets.
func userHasAutoReset(u *db.User) bool {
	if u == nil {
		return false
	}
	if u.TrafficResetDay >= 1 && u.TrafficResetDay <= 31 {
		return true
	}
	return u.TrafficResetDays > 0
}

// cycleResetEnforcer periodically checks every user's traffic reset window.
// When the window rolls over it re-enables any user who was disabled for
// exceeding quota and re-dispatches their nodes, restoring their rules to
// the kernel for the fresh cycle.
//
// This covers users who are globally disabled (all rules already removed from
// the kernel) and therefore receive no traffic — without this goroutine they
// would never reach the cycle-reset check in applyCounters.
//
// The re-push runs unconditionally after a reset, not only for re-enabled
// users: per-grant quota exclusions are evaluated at push time only, so a
// suppressed rule stays dead until something re-pushes even when the user was
// never globally disabled.
func (s *Server) cycleResetEnforcer() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCycle:
			return
		case <-ticker.C:
			users, err := db.ListUsers(s.DB)
			if err != nil {
				log.Printf("cycle: list users: %v", err)
				continue
			}
			for _, u := range users {
				if !userHasAutoReset(u) {
					continue
				}
				reset, err := db.CheckAndResetTrafficCycle(s.DB, u)
				if err != nil {
					log.Printf("cycle: check reset for user %d: %v", u.ID, err)
					continue
				}
				if !reset {
					continue
				}
				if u.Disabled && u.DisableReason.Valid && u.DisableReason.String == "流量超额" {
					if err := db.SetUserDisabled(s.DB, u.ID, false, ""); err != nil {
						log.Printf("cycle: re-enable user %d: %v", u.ID, err)
						continue
					}
				}
				// Quota exclusions are evaluated at push time only; a fresh
				// cycle must re-push or suppressed rules stay dead.
				if nodes, err := db.DistinctUserNodes(s.DB, u.ID); err == nil {
					for _, n := range nodes {
						if err := s.dispatchToNode(n); err != nil {
							log.Printf("cycle: re-dispatch node %d for user %d: %v", n, u.ID, err)
						}
					}
				}
			}
		}
	}
}

// landingSyncEnforcer keeps materialized landing-exit sets in step with
// subscription content when no page load resolves them. The first pass runs
// immediately and includes manual-URI users, backfilling existing deployments
// right after upgrade; the table then persists, so later restarts have no
// empty-set window.
func (s *Server) landingSyncEnforcer() {
	// If Stop() is called before this goroutine starts, skip the backfill pass
	// so we never touch the database after shutdown has begun.
	select {
	case <-s.stopLandingSync:
		return
	default:
	}
	s.landingSyncPass(true)
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopLandingSync:
			return
		case <-ticker.C:
			s.landingSyncPass(false)
		}
	}
}

// landingExpiryEnforcer periodically scans for landing exits whose expires_at
// has passed and disables them (present=0), then re-dispatches affected nodes
// so rules using those exits are removed from the kernel.
func (s *Server) landingExpiryEnforcer() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopLandingExpiry:
			return
		case <-ticker.C:
			expired, err := db.ExpiredLandingExits(s.DB)
			if err != nil {
				log.Printf("landing-expiry: query: %v", err)
				continue
			}
			for _, k := range expired {
				if _, err := s.DB.Exec(`UPDATE user_landing_exits SET present=0, updated_at=? WHERE user_id=? AND host=? AND port=?`,
					time.Now().Unix(), k.UserID, k.Host, k.Port); err != nil {
					log.Printf("landing-expiry: disable %d/%s:%d: %v", k.UserID, k.Host, k.Port, err)
					continue
				}
				log.Printf("landing-expiry: disabled expired exit user=%d %s:%d", k.UserID, k.Host, k.Port)
				s.redispatchUserExit(k.UserID, k.Host, k.Port)
			}
		}
	}
}

// Stop gracefully shuts down the server's background goroutines and the hub.
// It waits for both the periodic enforcers and any in-flight async dispatches
// to finish, so it must be called before closing the database connection.
func (s *Server) Stop() {
	s.stopOnce.Do(func() {
		if s.Hub != nil {
			s.Hub.Close()
		}
		close(s.stopExpiry)
		close(s.stopCycle)
		close(s.stopLandingSync)
		close(s.stopLandingExpiry)
		close(s.stopAlerts)
		close(s.stopAutoswitch)
		s.enforcerWg.Wait()
		close(s.stopAll)
		// Close the goAsync window (audit C-S3): from here on, under
		// asyncMu, goAsync refuses to Add to asyncWg, so the Wait below
		// cannot return while a late goroutine is still being added.
		s.asyncMu.Lock()
		s.asyncStopped = true
		s.asyncMu.Unlock()
		s.asyncWg.Wait()
	})
}

// goAsync starts fn in a goroutine unless the server is already stopped.
// It tracks the goroutine in asyncWg so Stop() can wait for it.
func (s *Server) goAsync(fn func()) {
	select {
	case <-s.stopAll:
		return
	default:
	}
	// The Add must be atomic against Stop's Wait (audit C-S3): Stop sets
	// asyncStopped under this same mutex before waiting, so an Add can
	// never land after the Wait has begun.
	s.asyncMu.Lock()
	if s.asyncStopped {
		s.asyncMu.Unlock()
		return
	}
	s.asyncWg.Add(1)
	s.asyncMu.Unlock()
	go func() {
		defer s.asyncWg.Done()
		select {
		case <-s.stopAll:
			return
		default:
		}
		fn()
	}()
}

// landingSyncPass syncs every user with a landing source. includeManualOnly
// widens the pass to users without a subscription — their set only changes on
// save, so the periodic pass skips them.
func (s *Server) landingSyncPass(includeManualOnly bool) {
	users, err := db.ListUsers(s.DB)
	if err != nil {
		log.Printf("landing: sync pass list users: %v", err)
		return
	}
	for _, u := range users {
		if !hasLandingSource(u) {
			continue
		}
		if !includeManualOnly && !hasDynamicSource(u) {
			continue
		}
		nodes, ok := s.resolveLandingExits(u, false)
		if !ok {
			continue
		}
		s.syncLandingExits(u, nodes)
	}
}

// userBillableTraffic is the account quota counter. It is the materialized
// billed total for the current cycle, already scaled by the user's rate.
func userBillableTraffic(u *db.User) int64 {
	if u == nil {
		return 0
	}
	return u.CycleBilled
}

// enforceUserQuota disables a user that has reached its traffic quota and
// re-pushes every node it had rule hops on so ActiveRuleHopsForPush (which
// excludes disabled users) removes them from the kernel. Quota 0 = unlimited.
//
// Enforcement reads cycle_billed. That counter is already scaled by the
// user's rate, so a raw counter still under the cap can already be over quota.
func (s *Server) enforceUserQuota(userID int64) {
	u, err := db.GetUserByID(s.DB, userID)
	if err != nil {
		log.Printf("quota: load user %d: %v", userID, err)
		return
	}
	billable := userBillableTraffic(u)
	if u.Disabled || u.TrafficQuotaBytes <= 0 || billable < u.TrafficQuotaBytes {
		return
	}
	if err := db.SetUserDisabled(s.DB, userID, true, "流量超额"); err != nil {
		log.Printf("quota: disable user %d: %v", userID, err)
		return
	}
	log.Printf("user %d disabled: traffic quota reached (billed %d / quota %d bytes)",
		userID, billable, u.TrafficQuotaBytes)
	nodes, err := db.DistinctUserNodes(s.DB, userID)
	if err != nil {
		log.Printf("quota: user %d nodes: %v", userID, err)
		return
	}
	for _, n := range nodes {
		if err := s.dispatchToNode(n); err != nil {
			log.Printf("quota: re-dispatch node %d after disabling user %d: %v", n, userID, err)
		}
	}
}

// enforcePerNodeQuota re-dispatches nodes affected by any per-node quota
// overrun for userID. Only nodes whose rules include a hop where quota > 0
// and used >= quota are targeted, so unrelated nodes are never churned.
func (s *Server) enforcePerNodeQuota(userID int64, nodeID int64) {
	exceeded, err := db.NodesExceedingQuota(s.DB, userID)
	if err != nil {
		log.Printf("quota: per-node check user %d: %v", userID, err)
		return
	}
	for _, excNode := range exceeded {
		affectedNodes, err := db.RulesAffectedByNode(s.DB, userID, excNode)
		if err != nil {
			log.Printf("quota: affected nodes for user %d node %d: %v", userID, excNode, err)
			continue
		}
		for _, n := range affectedNodes {
			if err := s.dispatchToNode(n); err != nil {
				log.Printf("quota: re-dispatch node %d after per-node quota user %d: %v", n, userID, err)
			}
		}
	}
}

// enforceExitQuota re-pushes the nodes carrying rules whose landing-exit
// ledger reached quota, so ActiveRuleHopsForPush drops exactly the rules
// pointed at the exhausted exit.
func (s *Server) enforceExitQuota(userID int64) {
	exceeded, err := db.ExitsExceedingQuota(s.DB, userID)
	if err != nil {
		log.Printf("quota: exit check user %d: %v", userID, err)
		return
	}
	for _, k := range exceeded {
		s.redispatchUserExit(userID, k.Host, k.Port)
	}
}

// dispatchToNode builds the panel-segment ruleset for nodeID from the
// rule_hops DB and dispatches it via the Hub (or unix socket for the
// self-node).
//
// The outcome is reflected on the nodes row so the panel UI can show
// sync status: success stamps last_apply_at and clears last_error;
// failure stamps last_error while preserving last_apply_at.
func (s *Server) dispatchToNode(nodeID int64) error {
	// Serialize per node (audit C-1): the snapshot build, the push and
	// the ack wait all happen under the node's lock, so the ruleset an
	// agent ends up with is always the newest snapshot, never an older
	// one that happened to be built or delivered late.
	lk := s.nodeDispatchLock(nodeID)
	lk.Lock()
	defer lk.Unlock()

	ruleHops, err := db.ActiveRuleHopsForPush(s.DB, nodeID)
	if err != nil {
		_ = db.MarkNodeDispatchError(s.DB, nodeID, err.Error())
		return err
	}
	rules, err := buildRulesChecked(s.DB, ruleHops)
	if err != nil {
		_ = db.MarkNodeDispatchError(s.DB, nodeID, err.Error())
		return err
	}
	rev := computeRev(rules)
	warning, err := s.Dispatcher.Dispatch(nodeID, rules, rev)
	if err != nil {
		_ = db.MarkNodeDispatchError(s.DB, nodeID, err.Error())
		return err
	}
	_ = db.MarkNodeApplied(s.DB, nodeID, warning)
	return nil
}

// dispatchAfterMutation wraps the common "CRUD-handler dispatches to a
// node and wants to surface failure to the admin doing the mutation"
// pattern.
func (s *Server) dispatchAfterMutation(w http.ResponseWriter, r *http.Request, nodeID int64, action string) {
	if err := s.dispatchToNode(nodeID); err != nil {
		setFlash(w, r, fmt.Sprintf("%s 已保存，但下发到节点失败：%v", action, err))
		log.Printf("dispatch node %d (%s): %v", nodeID, action, err)
		return
	}
	if n, err := db.GetNode(s.DB, nodeID); err == nil && n.LastWarning != "" {
		setFlash(w, r, fmt.Sprintf("%s 已保存，但 %s", action, n.LastWarning))
	}
}

// dispatchAfterFanout dispatches to every node touched by a user-scope
// mutation. Per-node errors are aggregated into a single flash because
// the flash cookie holds only one message.
// An overall timeout plus a bounded concurrency semaphore prevent a single
// offline/slow node from holding the HTTP request for the full per-node
// dispatch timeout.
func (s *Server) dispatchAfterFanout(w http.ResponseWriter, r *http.Request, nodeIDs []int64, action string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	type result struct {
		nodeID int64
		err    error
	}
	results := make(chan result, len(nodeIDs))
	var wg sync.WaitGroup

	// Bound concurrency so a large fanout doesn't hammer the database and
	// WebSocket hub all at once.
	const maxConcurrent = 4
	sem := make(chan struct{}, maxConcurrent)

	for _, n := range nodeIDs {
		wg.Add(1)
		go func(nodeID int64) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results <- result{nodeID: nodeID, err: ctx.Err()}
				return
			}
			defer func() { <-sem }()

			if err := ctx.Err(); err != nil {
				results <- result{nodeID: nodeID, err: err}
				return
			}
			results <- result{nodeID: nodeID, err: s.dispatchToNode(nodeID)}
		}(n)
	}
	wg.Wait()
	close(results)

	var failed []string
	for r := range results {
		if r.err != nil {
			log.Printf("dispatch node %d (%s): %v", r.nodeID, action, r.err)
			failed = append(failed, fmt.Sprintf("节点 %d: %v", r.nodeID, r.err))
		}
	}
	if len(failed) > 0 {
		sort.Strings(failed)
		setFlash(w, r, fmt.Sprintf("%s 已保存，但下发到 %d 个节点失败（%s）",
			action, len(failed), strings.Join(failed, "；")))
	}
}

// redispatchNodes re-pushes kernel state to every node a background (WS-driven)
// rule mutation touched. Dispatches run off the caller's goroutine.
func (s *Server) redispatchNodes(nodeIDs []int64) {
	for _, n := range nodeIDs {
		id := n
		s.goAsync(func() {
			if err := s.dispatchToNode(id); err != nil {
				log.Printf("dispatch node %d (规则变更): %v", id, err)
			}
		})
	}
}

// buildRules converts panel-side RuleHop rows into kernel-side nft.Rule
// values. Lookup tables are preloaded in bulk so the conversion is
// O(ruleHops) with no per-row queries.
func buildRules(d *sql.DB, ruleHops []*db.RuleHop) []nft.Rule {
	rules, _ := buildRulesChecked(d, ruleHops)
	return rules
}

func buildRulesChecked(d *sql.DB, ruleHops []*db.RuleHop) ([]nft.Rule, error) {
	ruleIDSet := map[int64]bool{}
	for _, rh := range ruleHops {
		ruleIDSet[rh.RuleID] = true
	}
	ruleIDs := make([]int64, 0, len(ruleIDSet))
	for id := range ruleIDSet {
		ruleIDs = append(ruleIDs, id)
	}
	ruleMap, err := db.RulesByIDs(d, ruleIDs)
	if err != nil {
		return nil, fmt.Errorf("读取规则失败: %w", err)
	}
	ownerSet := map[int64]bool{}
	for _, r := range ruleMap {
		if r != nil && r.OwnerID.Valid {
			ownerSet[r.OwnerID.Int64] = true
		}
	}
	ownerIDs := make([]int64, 0, len(ownerSet))
	for id := range ownerSet {
		ownerIDs = append(ownerIDs, id)
	}
	users, err := db.GetUsersByIDs(d, ownerIDs)
	if err != nil {
		return nil, fmt.Errorf("读取用户失败: %w", err)
	}
	hopCounts, err := db.RuleHopCounts(d, ruleIDs)
	if err != nil {
		return nil, fmt.Errorf("读取规则跳数失败: %w", err)
	}
	shapes, err := db.GrantShapes(d)
	if err != nil {
		return nil, fmt.Errorf("读取授权限速失败: %w", err)
	}

	// The last hop of each rule is the one whose target is the
	// user-supplied exit; earlier hops target the next node's
	// operator-configured relay address. Only the exit hop is marked
	// GuardExit so the agent applies the netguard destination policy to
	// exactly the user-controlled target (audit A1). Positions run
	// 0..hopCount-1 over the WHOLE rule — this push may carry only a
	// subset of a rule's hops (one node's worth), so the exit position
	// comes from hopCounts, not from the subset.

	rules := make([]nft.Rule, 0, len(ruleHops))
	for _, rh := range ruleHops {
		rule := nft.Rule{
			Proto:    rh.Proto,
			SrcPort:  rh.ListenPort,
			DestPort: rh.TargetPort,
			Comment:  rh.Comment,
			Mode:     rh.Mode,
			HopKey:   rh.HopKey,
			HopCount: hopCounts[rh.RuleID],
		}
		if rh.Position == hopCounts[rh.RuleID]-1 {
			rule.GuardExit = true
		}
		if r := ruleMap[rh.RuleID]; r != nil {
			rule.RuleID = r.ID
			rule.RuleName = r.Name
			if r.OwnerID.Valid {
				if u := users[r.OwnerID.Int64]; u != nil {
					rule.OwnerName = u.Username
					if u.Role == "admin" {
						rule.AllowPrivate = true
					}
				}
				// The cap is the grant on the rule's panel node (a single
				// node or a composite). Only the entry hop is shaped, so a
				// chain is not queued again on later hops. Mode stays as the
				// operator set it: kernel rules use nft+tc, userspace rules
				// keep their own token bucket at the same Mbps.
				if rh.Position == 0 {
					if gs, ok := shapes[[2]int64{r.OwnerID.Int64, r.NodeID}]; ok && gs.RateMbps > 0 && gs.GrantID > 0 {
						rule.ShapeGroup = gs.GrantID
						rule.RateMBytes = int(gs.RateMbps)
					}
				}
			}
		}
		if resolver.IsHostname(rh.TargetHost) {
			rule.DestHost = rh.TargetHost
		} else {
			rule.DestIP = rh.TargetHost
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// computeRev returns a stable hash of the ruleset so a reconnecting
// agent whose last_applied_rev matches can be skipped. Determinism
// hinges on ActiveRuleHopsForPush returning rows in a stable order
// (it sorts by listen_port).
//
// Rule metadata is panel-side display info, not part of the data plane;
// exclude it so a rule rename does not force a redundant re-apply on
// reconnecting nodes. HopKey stays in the hash: it is the hop's identity,
// and the agent must receive a new key before it tags the next sample.
func computeRev(rules []nft.Rule) string {
	bare := make([]nft.Rule, len(rules))
	for i, r := range rules {
		r.RuleID = 0
		r.RuleName = ""
		r.OwnerName = ""
		bare[i] = r
	}
	h := sha256.New()
	b, _ := json.Marshal(bare)
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(securityHeaders)
	r.Use(logRequests)
	r.Get("/healthz", s.healthz)
	r.HandleFunc("/v1/agents", s.Hub.ServeWS)
	r.Get("/v1/binary", s.serveBinary)
	r.Get("/v1/install-agent", s.serveInstallAgent)
	r.Get("/v1/po0-exit", s.servePo0Exit)
	r.Get("/po0fw/{name}", s.servePo0FWAsset)

	// --- JSON API ---
	r.Route("/api", func(r chi.Router) {
		r.Use(s.csrfProtect)
		r.Post("/login", s.apiLogin)
		r.Post("/logout", s.apiLogout)
		r.Get("/branding", s.apiBranding)
		r.Get("/branding/logo", s.apiServeBrandingLogo)

		r.Group(func(r chi.Router) {
			r.Use(s.requireAPIAuth)
			r.Get("/me", s.apiMe)
			r.Post("/change-password", s.apiChangePassword)
			r.Get("/probe", s.probeEndpoint)
			r.Get("/probe-chain", s.probeChainEndpoint)
			// Doc images: any logged-in user (admin or user) can view.
			r.Get("/docs/assets/{name}", s.apiServeDocAsset)
		})

		// Admin routes
		r.Group(func(r chi.Router) {
			r.Use(s.requireAPIAuth, s.requireRole("admin"))

			r.Get("/probe-hop", s.probeHopEndpoint)
			r.Get("/dashboard", s.apiDashboard)
			r.Get("/reconcile", s.apiReconcile)
			r.Post("/reconcile/scan-alerts", s.apiBatchAScanNow)
			r.Get("/daily-reports", s.apiListDailyReports)
			r.Post("/daily-reports/run", s.apiRunDailyReport)
			r.Post("/sub-fetch", s.apiSubFetch)
			r.Get("/node-roles", s.apiGetNodeRoles)
			r.Get("/nodes", s.apiListNodes)
			r.Post("/nodes", s.apiCreateNode)
			r.Post("/nodes/probe-latency", s.apiProbeNodeList)
			r.Get("/nodes/{id}", s.apiGetNode)
			r.Get("/nodes/{id}/logs", s.apiNodeLogs)
			r.Get("/nodes/{id}/counter-snapshot", s.apiNodeCounterSnapshot)
			r.Post("/nodes/{id}/rename", s.apiRenameNode)
			r.Post("/nodes/{id}/relay-host", s.apiSetNodeRelayHost)
			r.Post("/nodes/{id}/relay-host-v6", s.apiSetNodeRelayHostV6)
			r.Post("/nodes/{id}/cf", s.apiSetNodeCF)
			r.Post("/nodes/{id}/backend-ip", s.apiSetNodeBackendIP)
		r.Post("/nodes/{id}/egress-ip", s.apiSetNodeEgressIP)
			r.Post("/nodes/{id}/cf-lookup", s.apiLookupNodeCF)
			r.Post("/nodes/{id}/cf-resync", s.apiResyncNodeCF)
			r.Post("/nodes/{id}/port-range", s.apiUpdateNodePortRange)
			r.Post("/nodes/{id}/resync", s.apiResyncNode)
			r.Post("/nodes/{id}/reset-token", s.apiResetNodeToken)
			r.Post("/nodes/{id}/upgrade", s.apiUpgradeNode)
			r.Delete("/nodes/{id}", s.apiDeleteNode)
			r.Post("/nodes/{id}/toggle", s.apiToggleNode)
			r.Post("/nodes/{id}/owner", s.apiUpdateNodeOwner)
			r.Post("/nodes/reorder", s.apiReorderNodes)
			r.Get("/nodes/folders", s.apiListNodeFolders)
			r.Post("/nodes/folders", s.apiCreateNodeFolder)
			r.Patch("/nodes/folders/{id}", s.apiRenameNodeFolder)
			r.Delete("/nodes/folders/{id}", s.apiDeleteNodeFolder)
			r.Post("/nodes/{id}/ops", s.apiUpdateNodeOps)
			r.Post("/nodes/resync-all", s.apiResyncAllNodes)
			r.Post("/nodes/upgrade-all", s.apiUpgradeAllNodes)
			r.Post("/nodes/{id}/rate-multiplier", s.apiSetNodeRateMultiplier)
			r.Post("/nodes/{id}/unidirectional", s.apiSetNodeUnidirectional)
			r.Post("/nodes/{id}/no-direct-exit", s.apiSetNodeNoDirectExit)
			r.Get("/nodes/{id}/hops", s.apiListNodeHops)
			r.Post("/nodes/{id}/hops", s.apiUpdateNodeHops)
			r.Post("/nodes/{id}/roles", s.apiUpdateNodeRolesMask)
			r.Get("/nodes/{id}/bindings", s.apiListNodeBindings)
			r.Post("/nodes/{id}/bindings", s.apiUpdateNodeBindings)
			r.Get("/nodes/{id}/downstream-bindings", s.apiListNodeDownstreamBindings)
			r.Post("/nodes/{id}/downstream-bindings", s.apiUpdateNodeDownstreamBindings)
			r.Get("/node-bindings", s.apiListAllNodeBindings)

			r.Get("/settings", s.apiGetSettings)
			r.Post("/settings", s.apiSaveSettings)
			r.Get("/settings/po0-whitelist", s.apiPo0FWWhitelist)
			r.Post("/settings/po0-module", s.apiIssuePo0FWModule)
			r.Post("/settings/logo", s.apiUploadPanelLogo)
			r.Delete("/settings/logo", s.apiClearPanelLogo)
			r.Get("/settings/update", s.apiGetPanelUpdate)
			r.Post("/settings/update", s.apiStartPanelUpdate)
			r.Get("/settings/migrate", s.apiExportMigrate)
			r.Post("/settings/migrate", s.apiImportMigrate)
			r.Delete("/settings/migrate", s.apiCancelStagedMigrate)
			r.Get("/settings/backup", s.apiBackupStatus)
			r.Get("/settings/cf-records", s.apiListCFRecords)
			r.Post("/settings/cf-records", s.apiCreateCFRecord)
			r.Delete("/settings/cf-records/{id}", s.apiDeleteCFRecord)
			r.Post("/node-roles", s.apiSetNodeRoles)

			r.Get("/topology", func(w http.ResponseWriter, req *http.Request) { s.apiTopology(w, req, true) })
			r.Get("/topology/segment-history", func(w http.ResponseWriter, req *http.Request) { s.apiSegmentHistory(w, req, true) })
			r.Post("/line-groups", func(w http.ResponseWriter, req *http.Request) { s.apiCreateLineGroup(w, req, true) })
			r.Get("/line-groups/{id}", func(w http.ResponseWriter, req *http.Request) { s.apiGetLineGroup(w, req, true) })
			r.Post("/line-groups/{id}/update", func(w http.ResponseWriter, req *http.Request) { s.apiUpdateLineGroup(w, req, true) })
			r.Post("/line-groups/{id}/chains", func(w http.ResponseWriter, req *http.Request) { s.apiAddLineGroupChain(w, req, true) })
			r.Delete("/line-groups/{id}/chains/{chainID}", func(w http.ResponseWriter, req *http.Request) { s.apiDeleteLineGroupChain(w, req, true) })
			r.Delete("/line-groups/{id}", func(w http.ResponseWriter, req *http.Request) { s.apiDeleteLineGroup(w, req, true) })
			r.Post("/line-groups/{id}/switch", func(w http.ResponseWriter, req *http.Request) { s.apiSwitchLineGroup(w, req, true) })
			r.Post("/line-groups/{id}/adopt", func(w http.ResponseWriter, req *http.Request) { s.apiAdoptLineGroup(w, req, true) })
			r.Post("/line-groups/{id}/retest", func(w http.ResponseWriter, req *http.Request) { s.apiRetestLineGroup(w, req, true) })
			r.Get("/line-groups/{id}/switch-log", func(w http.ResponseWriter, req *http.Request) { s.apiLineGroupSwitchLog(w, req, true) })

			r.Get("/rules", s.apiListRules)
			r.Post("/rules", s.apiCreateRule)
			r.Get("/rules/{id}", s.apiGetRule)
			r.Put("/rules/{id}", s.apiUpdateRule)
			r.Post("/rules/{id}/toggle", s.apiToggleRule)
			r.Delete("/rules/{id}", s.apiDeleteRule)
			r.Post("/rules/{id}/hops/{pos}/reallocate", s.apiReallocateRuleHop)
			r.Post("/rules/{id}/rewire/preview", s.apiRewirePreview)

			r.Get("/users/{id}", s.apiGetUser)
			r.Post("/users", s.apiCreateUser)
			r.Post("/users/{id}/grants", s.apiGrantNode)
			r.Delete("/users/{id}/grants/{nodeID}", s.apiRevokeNode)
			r.Post("/users/{id}/grants/batch-revoke", s.apiBatchRevokeNodes)
			r.Post("/users/{id}/quota", s.apiSetUserQuota)
			r.Post("/users/{id}/max-forwards", s.apiSetMaxForwards)
			r.Post("/users/{id}/landing", s.apiSetUserLanding)
			r.Post("/users/{id}/expiry", s.apiSetUserExpiry)
			r.Post("/users/{id}/reset-traffic", s.apiResetUserTraffic)
			r.Post("/users/{id}/reset-days", s.apiSetResetDays)
			r.Post("/users/{id}/nodes/{nodeID}/max-forwards", s.apiSetPerNodeMaxForwards)
			r.Post("/users/{id}/nodes/{nodeID}/quota", s.apiSetPerNodeQuota)
			r.Post("/users/{id}/nodes/{nodeID}/rate", s.apiSetPerNodeRate)
			r.Post("/users/{id}/nodes/{nodeID}/reset-traffic", s.apiResetPerNodeTraffic)
			r.Get("/users/{id}/landing-exits", s.apiListUserLandingExits)
			r.Post("/users/{id}/landing-exits/quota", s.apiSetLandingExitQuota)
			r.Post("/users/{id}/landing-exits/reset", s.apiResetLandingExitTraffic)
			r.Post("/users/{id}/landing-exits/delete", s.apiDeleteLandingExit)
			r.Post("/users/{id}/landing-exits/rename", s.apiRenameLandingExit)
			r.Post("/users/{id}/landing-exits/expires", s.apiSetLandingExitExpires)

			r.Get("/users", s.apiListUsers)
			r.Post("/users/reorder", s.apiReorderUsers)
			r.Patch("/users/{id}/profile", s.apiUpdateUserProfile)
			r.Post("/users/{id}/admin-note", s.apiSetAdminNote)
			r.Post("/users/{id}/group", s.apiSetUserGroup)
			r.Post("/users/batch-group", s.apiBatchSetUserGroup)
			r.Post("/users/batch", s.apiBatchUsers)
			r.Get("/user-folders", s.apiListUserFolders)
			r.Post("/user-folders", s.apiCreateUserFolder)
			r.Patch("/user-folders/{id}", s.apiRenameUserFolder)
			r.Delete("/user-folders/{id}", s.apiDeleteUserFolder)
			r.Post("/users/{id}/toggle", s.apiToggleUser)
			r.Post("/users/{id}/reset-password", s.apiResetUserPassword)
			r.Post("/users/{id}/requests/{reqID}/done", s.apiCloseUserRequest)
			r.Delete("/users/{id}", s.apiDeleteUser)
			r.Post("/grants/batch-apply", s.apiBatchApplyGrants)

			// Audit log (read-only view of operator actions)
			r.Get("/audit-logs", s.apiListAuditLogs)

			// Announcements
			r.Get("/announcements", s.apiListAnnouncements)
			r.Post("/announcements", s.apiCreateAnnouncement)
			r.Put("/announcements/{id}", s.apiUpdateAnnouncement)
			r.Patch("/announcements/{id}", s.apiPatchAnnouncementFlags)
			r.Delete("/announcements/{id}", s.apiDeleteAnnouncement)

			// Usage docs (admin write). Static paths before {id}.
			r.Get("/docs", s.apiListDocs)
			r.Post("/docs", s.apiCreateDoc)
			r.Post("/docs/upload", s.apiUploadDocAsset)
			r.Post("/docs/reorder", s.apiReorderDocs)
			r.Get("/docs/{id}", s.apiGetDoc)
			r.Put("/docs/{id}", s.apiUpdateDoc)
			r.Post("/docs/{id}/published", s.apiSetDocPublished)
			r.Post("/docs/{id}/move", s.apiMoveDoc)
			r.Delete("/docs/{id}", s.apiDeleteDoc)

			// Node repository
			r.Get("/node-repo", s.apiListNodeRepo)
			r.Post("/node-repo", s.apiCreateNodeRepoEntry)
			r.Post("/node-repo/reorder", s.apiReorderNodeRepo)
			r.Get("/node-repo/{id}/users", s.apiListNodeRepoUsers)
			r.Get("/node-repo/{id}/probe-dns", s.apiProbeNodeRepoDNS)
			r.Patch("/node-repo/{id}", s.apiUpdateNodeRepoEntry)
			r.Post("/node-repo/{id}/backend-ip", s.apiSetNodeRepoBackendIP)
			r.Post("/node-repo/{id}/cf-resync", s.apiResyncNodeRepoCF)
			r.Post("/node-repo/cf-lookup", s.apiLookupNodeRepoCF)
			r.Post("/node-repo/batch-group", s.apiBatchSetNodeRepoGroup)
			r.Post("/node-repo/batch-delete", s.apiBatchDeleteNodeRepoEntries)
			r.Post("/node-repo/batch-import", s.apiBatchImportNodeRepo)
			r.Post("/node-repo/assign", s.apiAssignRepoToUsers)
			r.Post("/node-repo/{id}/sync-expiry", s.apiSyncNodeRepoExpiry)
			r.Delete("/node-repo/{id}", s.apiDeleteNodeRepoEntry)
			r.Get("/node-repo-folders", s.apiListNodeRepoFolders)
			r.Post("/node-repo-folders", s.apiCreateNodeRepoFolder)
			r.Patch("/node-repo-folders/{id}", s.apiRenameNodeRepoFolder)
			r.Delete("/node-repo-folders/{id}", s.apiDeleteNodeRepoFolder)
			r.Post("/users/{id}/assign-repo", s.apiAssignRepoToUser)

		})

		// User routes. Rule create/update/delete stay for older clients and tests.
		// The panel no longer links here: users import a subscription and may
		// only toggle rules an admin already created.
		r.Group(func(r chi.Router) {
			r.Use(s.requireAPIAuth, s.requireRole("user"))
			r.Get("/my", s.apiMyDashboard)
			r.Get("/my/subscribe", s.apiMySubscribe)
			r.Get("/my/subscribe/latency", s.apiMySubscribeLatency)
			r.Post("/my/subscribe/rotate", s.apiMyRotateSubscribe)
			r.Post("/my/requests", s.apiMyCreateRequest)
			r.Get("/my/landing-nodes", s.apiMyLandingNodes)
			r.Get("/my/announcements", s.apiMyAnnouncements)
			r.Post("/my/announcements/{id}/read", s.apiMarkAnnouncementRead)
			r.Get("/my/login-announcement", s.apiMyLoginAnnouncement)
			r.Get("/my/docs", s.apiMyDocs)
			r.Get("/my/docs/{id}", s.apiMyGetDoc)
			r.Get("/my/topology", func(w http.ResponseWriter, req *http.Request) { s.apiTopology(w, req, false) })
			r.Get("/my/topology/segment-history", func(w http.ResponseWriter, req *http.Request) { s.apiSegmentHistory(w, req, false) })
			r.Post("/my/line-groups", func(w http.ResponseWriter, req *http.Request) { s.apiCreateLineGroup(w, req, false) })
			r.Get("/my/line-groups/{id}", func(w http.ResponseWriter, req *http.Request) { s.apiGetLineGroup(w, req, false) })
			r.Post("/my/line-groups/{id}/update", func(w http.ResponseWriter, req *http.Request) { s.apiUpdateLineGroup(w, req, false) })
			r.Post("/my/line-groups/{id}/chains", func(w http.ResponseWriter, req *http.Request) { s.apiAddLineGroupChain(w, req, false) })
			r.Delete("/my/line-groups/{id}/chains/{chainID}", func(w http.ResponseWriter, req *http.Request) { s.apiDeleteLineGroupChain(w, req, false) })
			r.Delete("/my/line-groups/{id}", func(w http.ResponseWriter, req *http.Request) { s.apiDeleteLineGroup(w, req, false) })
			r.Post("/my/line-groups/{id}/switch", func(w http.ResponseWriter, req *http.Request) { s.apiSwitchLineGroup(w, req, false) })
			r.Post("/my/line-groups/{id}/adopt", func(w http.ResponseWriter, req *http.Request) { s.apiAdoptLineGroup(w, req, false) })
			r.Post("/my/line-groups/{id}/retest", func(w http.ResponseWriter, req *http.Request) { s.apiRetestLineGroup(w, req, false) })
			r.Get("/my/line-groups/{id}/switch-log", func(w http.ResponseWriter, req *http.Request) { s.apiLineGroupSwitchLog(w, req, false) })
			r.Get("/my/rules", s.apiMyListRules)
			r.Get("/my/rules/{id}", s.apiMyGetRule)
			r.Post("/my/rules", s.apiMyCreateRule)
			r.Put("/my/rules/{id}", s.apiMyUpdateRule)
			r.Post("/my/rules/{id}/toggle", s.apiMyToggleRule)
			r.Delete("/my/rules/{id}", s.apiMyDeleteRule)
			r.Get("/my/token", s.apiMyGetToken)
			r.Post("/my/token", s.apiMyCreateToken)
			r.Delete("/my/token", s.apiMyDeleteToken)
			r.Post("/my/token/refresh", s.apiMyRefreshToken)
			r.Post("/my/token/toggle", s.apiMyToggleToken)
		})

		r.Group(func(r chi.Router) {
			r.Use(s.requireAPIAuth)
			// Self-service rename is disabled; handler returns 403 for old clients.
			r.Post("/my/username", s.apiChangeUsername)
			r.Get("/ws/speed", s.apiSpeedWS)
		})
	})

	// Outbound client subscription. The token in the URL is random; the database
	// stores AES-GCM ciphertext plus a hash. The key is sub_token.key or
	// NFT_SUB_TOKEN_KEY, not a column in panel.db.
	r.Group(func(r chi.Router) {
		r.Use(s.requireSubTokenAuth)
		r.Get("/api/v1/sub", s.apiPublicSub)
		r.Get("/api/v1/clash.yaml", s.apiPublicClash)
		r.Get("/api/v1/mihomo.yaml", s.apiPublicClash)
	})

	// Public API (token auth)
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(s.requireTokenAuth)
		r.Get("/info", s.apiTokenInfo)
	})

	r.NotFound(spaHandler().ServeHTTP)

	return r
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if err := s.DB.PingContext(r.Context()); err != nil {
		log.Printf("healthz: %v", err)
		http.Error(w, "db unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintln(w, `{"ok":true}`)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, requestLogPath(r.URL.Path))
		next.ServeHTTP(w, r)
	})
}

// requestLogPath hides the Po0 module key. That key is the only thing standing
// between a log line and the firewall credential inside the served script.
func requestLogPath(path string) string {
	if strings.HasPrefix(path, "/po0fw/") {
		return "/po0fw/…"
	}
	return path
}
