package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"nft/internal/db"
)

// ---------------------------------------------------------------------------
// Switch execution. A switch is exactly the rule-edit chain change with
// extra guards: a full precheck inside one immediate transaction (the
// candidate must not push the rule into the push-exclusion set, quotas are
// recounted for the candidate's hop count, ports are trialled on new nodes),
// then a synchronous dispatch whose entry-node result decides
// applied / degraded / failed_rolled_back.
// ---------------------------------------------------------------------------

var (
	errSwitchRateLimited = errors.New("全局切换限速中，请稍后再试")
	errSwitchNoop        = errors.New("目标链已是当前链")
	// errSwitchStaleChain: the engine decided from a snapshot of the
	// active chain, but the rule's live chain no longer matches it —
	// a human edited the chain in between. The switch is refused so
	// the manual edit is never silently overwritten (N-A2).
	errSwitchStaleChain = errors.New("链路已在决策后被修改，放弃本次自动切换")
)

type switchOpts struct {
	reason         string // hard_fail | quality | manual | rollback
	actor          string // system | admin:<id> | user:<id>
	bypassRate     bool
	allowRollback  bool
	resolveDriftTo int64 // when >0, adopt this chain as active without regen (drift adoption)
	// expectActiveVias, when non-nil, is the active candidate's via
	// list as the decider saw it; execution refuses with
	// errSwitchStaleChain when the rule's live chain has moved on.
	// Only the engine's automatic paths set it — manual switches are
	// intentional overwrites and leave it nil.
	expectActiveVias []int64
}

// executeLineGroupSwitch switches a group to the target candidate. It
// returns the log result ("applied" | "degraded" | "failed_rolled_back")
// or an error when the switch was refused before any change (precheck,
// rate limit, already-active). It takes the group lock itself — callers
// that already hold it (the decision engine) must use execSwitchLocked.
func (s *Server) executeLineGroupSwitch(groupID, targetChainID int64, reason, actor string) (string, error) {
	return s.switchChain(groupID, targetChainID, switchOpts{
		reason: reason, actor: actor, allowRollback: reason == "quality" || reason == "manual",
	})
}

// execSwitchLocked is executeLineGroupSwitch for callers already holding
// the group lock. expectActiveVias is the active candidate's via list as
// the decider saw it (see switchOpts.expectActiveVias, N-A2).
func (s *Server) execSwitchLocked(groupID, targetChainID int64, reason, actor string, expectActiveVias []int64) (string, error) {
	return s.switchChainLocked(groupID, targetChainID, switchOpts{
		reason: reason, actor: actor, allowRollback: reason == "quality" || reason == "manual",
		expectActiveVias: expectActiveVias,
	})
}

func (s *Server) switchChain(groupID, targetChainID int64, opts switchOpts) (string, error) {
	rt := s.asw()
	lock := rt.groupLock(groupID)
	lock.Lock()
	defer lock.Unlock()
	return s.switchChainLocked(groupID, targetChainID, opts)
}

// switchChainLocked is switchChain with the group lock already held (the
// engine holds it across decide+execute so no second decision can race the
// dispatch; the rollback recursion re-enters here directly).
func (s *Server) switchChainLocked(groupID, targetChainID int64, opts switchOpts) (string, error) {
	cfg := s.autoswitchCfg()
	if !opts.bypassRate {
		if limited, _ := s.aswRateLimited(cfg, time.Now().Unix()); limited {
			return "", errSwitchRateLimited
		}
	}
	g, err := db.GetLineGroup(s.DB, groupID)
	if err != nil || g == nil {
		return "", fmt.Errorf("线路组不存在")
	}
	r, err := db.GetRule(s.DB, g.RuleID)
	if err != nil || r == nil {
		return "", fmt.Errorf("线路组所属规则不存在")
	}
	target, err := db.GetLineGroupChain(s.DB, targetChainID)
	if err != nil || target == nil || target.GroupID != groupID {
		return "", fmt.Errorf("目标候选链不存在")
	}
	if g.ActiveChain == targetChainID && opts.resolveDriftTo == 0 {
		return "", errSwitchNoop
	}
	// N-A2 recheck: the decision was made from a snapshot taken at the
	// start of the cycle; if the rule's live chain no longer matches
	// the snapshot's active candidate, a human edited it in between —
	// refuse rather than silently overwrite the manual edit (the
	// caller turns this into the group's drift state).
	if opts.expectActiveVias != nil && !db.ViasEqual(s.currentLogicalVias(r), opts.expectActiveVias) {
		return "", errSwitchStaleChain
	}
	fromChainID := g.ActiveChain
	now := time.Now().Unix()

	// Drift adoption: the rule already runs this chain (a human put it
	// there); only the bookkeeping pointer moves, nothing is dispatched.
	if opts.resolveDriftTo > 0 {
		if err := db.RunImmediateTx(context.Background(), s.DB, func(tx db.DBTX) error {
			if err := db.SetLineGroupActive(tx, groupID, targetChainID, now); err != nil {
				return err
			}
			_, err := db.InsertSwitchLog(tx, &db.SwitchLogEntry{
				GroupID: groupID, RuleID: r.ID, At: now, FromChain: &fromChainID, ToChain: targetChainID,
				Reason: opts.reason, Actor: opts.actor, Result: "applied",
				Detail: "采纳当前链为基准（drift 处置）",
			})
			return err
		}); err != nil {
			return "", err
		}
		return "applied", nil
	}

	// Expand the candidate exactly like the rule-edit path does, preserving
	// the exit hop's NAT mode from the live chain (apiUpdateRule keeps the
	// stored mode when the request does not carry one).
	hops, _, err := s.hopsForChain(r.NodeID, target.ViaNodeIDs, "", "")
	if err != nil {
		return "", fmt.Errorf("候选链不可行：%w", err)
	}
	oldHops, err := db.ListRuleHops(s.DB, r.ID)
	if err != nil {
		return "", err
	}
	if len(oldHops) > 0 && len(hops) > 0 {
		hops[len(hops)-1].Mode = oldHops[len(oldHops)-1].Mode
	}

	var owner *db.User
	if r.OwnerID.Valid {
		owner, _ = db.GetUserByID(s.DB, r.OwnerID.Int64)
	}
	// Edit-path grant check: user-owned rules are governed by the user
	// rule-edit path, which requires a grant row for the entry and every
	// via (a revoked grant is a hard refusal there). Admin-owned rules
	// follow the admin path, which has no grant concept.
	if owner != nil && owner.Role == "user" {
		for _, nid := range append([]int64{r.NodeID}, target.ViaNodeIDs...) {
			if nid == 0 {
				continue
			}
			if _, err := db.GetNodeGrant(s.DB, owner.ID, nid); err != nil {
				return "", fmt.Errorf("预检未通过：节点 %d 无授权（授权已收回或未授予）", nid)
			}
		}
	}
	newRule := *r
	newRule.ViaNodeIDs = append([]int64{}, target.ViaNodeIDs...)

	// Node rows for the port trial are loaded BEFORE the transaction: the
	// immediate tx pins the pool's only connection (in-memory and
	// single-conn deployments), so any s.DB read inside the closure would
	// deadlock. Everything inside the closure uses tx only.
	nodeByID := map[int64]*db.Node{}
	{
		oldNodes := map[int64]bool{}
		for _, h := range oldHops {
			oldNodes[h.NodeID] = true
		}
		for _, h := range hops {
			if oldNodes[h.NodeID] {
				continue
			}
			node, err := db.GetNode(s.DB, h.NodeID)
			if err != nil || node == nil {
				return "", fmt.Errorf("节点 %d 不存在", h.NodeID)
			}
			nodeByID[h.NodeID] = node
		}
	}

	var logID int64
	var affected []int64
	err = db.RunImmediateTx(context.Background(), s.DB, func(tx db.DBTX) error {
		// Precheck 1: switching must not push the rule into the exclusion
		// set (that would silently take it offline).
		hopVias := make([]int64, 0, len(hops))
		for _, h := range hops {
			hopVias = append(hopVias, h.ViaNodeID)
		}
		if reason, err := db.SwitchExclusionReason(tx, r, hopVias); err != nil {
			return err
		} else if reason != "" {
			return fmt.Errorf("预检未通过：%s", reason)
		}
		// Precheck 2: forward quota recounted for the candidate's hop
		// count, same call shape as the user rule-edit path. Only
		// user-owned rules are quota-checked — the admin edit path has no
		// such check (admin accounts carry max_forwards=0 by default).
		if owner != nil && owner.Role == "user" {
			if err := s.checkUserRuleQuota(tx, owner, len(hops), len(oldHops)); err != nil {
				return fmt.Errorf("预检未通过：%w", err)
			}
		}
		// Precheck 3: port capacity on nodes the rule does not already
		// occupy (RegenerateRule re-checks while assigning; this trial
		// keeps the failure a clean refusal instead of a half-regen).
		oldNodes := map[int64]bool{}
		for _, h := range oldHops {
			oldNodes[h.NodeID] = true
		}
		for _, h := range hops {
			if oldNodes[h.NodeID] {
				continue
			}
			node := nodeByID[h.NodeID]
			if node == nil {
				return fmt.Errorf("节点 %d 不存在", h.NodeID)
			}
			occ, err := db.OccupiedPortsOnNode(tx, h.NodeID, r.Proto, r.ID)
			if err != nil {
				return err
			}
			ranges, err := db.ParsePortRange(node.PortRange)
			if err != nil {
				return fmt.Errorf("节点 %s 端口范围无效：%w", node.Name, err)
			}
			capacity := 0
			for _, pr := range ranges {
				capacity += pr[1] - pr[0] + 1
			}
			if capacity > 0 && len(occ) >= capacity {
				return fmt.Errorf("预检未通过：节点 %s 端口已满", node.Name)
			}
		}
		if err := db.UpdateRuleHeader(tx, &newRule); err != nil {
			return err
		}
		var err error
		_, _, affected, err = db.RegenerateRule(tx, &newRule, hops, nil)
		if err != nil {
			return err
		}
		if err := db.SetLineGroupActive(tx, groupID, targetChainID, now); err != nil {
			return err
		}
		id, err := db.InsertSwitchLog(tx, &db.SwitchLogEntry{
			GroupID: groupID, RuleID: r.ID, At: now, FromChain: &fromChainID, ToChain: targetChainID,
			Reason: opts.reason, Actor: opts.actor, Result: "pending",
		})
		if err != nil {
			return err
		}
		logID = id
		return nil
	})
	if err != nil {
		return "", err
	}

	// Synchronous dispatch: entry first (its failure decides rollback),
	// remaining affected nodes concurrently.
	entryErr := s.dispatchToNode(r.NodeID)
	var otherErr error
	{
		rest := make([]int64, 0, len(affected))
		for _, nid := range affected {
			if nid != r.NodeID {
				rest = append(rest, nid)
			}
		}
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		var mu sync.Mutex
		for _, nid := range rest {
			wg.Add(1)
			sem <- struct{}{}
			go func(nid int64) {
				defer wg.Done()
				defer func() { <-sem }()
				if err := s.dispatchToNode(nid); err != nil {
					mu.Lock()
					if otherErr == nil {
						otherErr = err
					}
					mu.Unlock()
				}
			}(nid)
		}
		wg.Wait()
	}

	result := "applied"
	detail := ""
	switch {
	case entryErr != nil && opts.allowRollback:
		// Quality/manual switches must not strand the rule on a chain the
		// entry node refused: switch back to the previous candidate.
		rbRes, rbErr := s.switchChainLocked(groupID, fromChainID, switchOpts{
			reason: "rollback", actor: "system", bypassRate: true, allowRollback: false,
		})
		if rbErr == nil && rbRes == "applied" {
			result = "failed_rolled_back"
			detail = "入口节点下发失败，已自动回滚：" + entryErr.Error()
		} else {
			result = "degraded"
			detail = "入口节点下发失败且回滚未完全成功：" + entryErr.Error()
		}
	case entryErr != nil:
		// Hard switches accept a degraded landing: the old chain was dead
		// anyway; the rule self-heals on the next dispatch/reconcile.
		result = "degraded"
		detail = "入口节点下发失败：" + entryErr.Error()
	case otherErr != nil:
		result = "degraded"
		detail = "部分中转节点下发失败：" + otherErr.Error()
	}
	if err := db.UpdateSwitchLogResult(s.DB, logID, result, detail); err != nil {
		log.Printf("autoswitch: update switch log %d: %v", logID, err)
	}
	return result, nil
}
