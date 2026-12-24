package plugin

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"uinput-dra-driver/internal/cdi"
)

// Start launches the background publish and reconcile loops. A zero or
// negative PublishInterval disables publish ticks (useful for tests); a zero or
// negative ReconcileInterval disables reconciliation.
func (p *Plugin) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p.startMu.Lock()
	defer p.startMu.Unlock()
	if p.started {
		return errors.New("插件已启动")
	}
	runCtx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	p.started = true
	if p.cfg.PublishInterval > 0 {
		p.wg.Add(1)
		go p.publishLoop(runCtx)
	}
	if p.cfg.ReconcileInterval > 0 {
		p.wg.Add(1)
		go p.reconcileLoop(runCtx)
	}
	return nil
}

// Stop cancels background loops and waits for them to finish.
func (p *Plugin) Stop() {
	p.startMu.Lock()
	started := p.started
	cancel := p.cancel
	p.startMu.Unlock()
	if started && cancel != nil {
		cancel()
	}
	p.wg.Wait()
}

func (p *Plugin) reconcileLoop(ctx context.Context) {
	defer p.wg.Done()
	p.runReconcileTick(ctx)
	if p.cfg.ReconcileInterval <= 0 {
		return
	}
	ticker := time.NewTicker(p.cfg.ReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.runReconcileTick(ctx)
		}
	}
}

func (p *Plugin) reconcileTimeout() time.Duration {
	timeout := p.cfg.AgentTimeout*2 + 10*time.Second
	if timeout < 30*time.Second {
		timeout = 30 * time.Second
	}
	return timeout
}

func (p *Plugin) runReconcileTick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, p.reconcileTimeout())
	defer cancel()
	p.ReconcileOnce(tctx)
}

// ReconcileOnce checks persisted claims against the API server and cleans up
// stale claims, stale pod registrations, stale agent pairs and CDI files.
func (p *Plugin) ReconcileOnce(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.reconcileLocked(ctx)
}

func (p *Plugin) reconcileLocked(ctx context.Context) {
	logger := p.log(ctx)

	lk, err := p.lockState()
	if err != nil {
		logger.Error(err, "Reconcile：锁定状态失败")
		return
	}
	st, _, err := p.loadStateLocked()
	lockErr := lk.release()
	if err != nil {
		logger.Error(err, "Reconcile：加载状态失败")
		return
	}
	if lockErr != nil {
		logger.Error(lockErr, "Reconcile：释放状态锁失败")
		return
	}

	cleanups := make(map[string]string)
	partials := make(map[string][]string)  // claim UID -> active local pod UIDs
	additions := make(map[string][]string) // claim UID -> active pods missing from state

	if len(st.Claims) > 0 {
		claimUIDs := make([]string, 0, len(st.Claims))
		for uid := range st.Claims {
			claimUIDs = append(claimUIDs, uid)
		}
		sort.Strings(claimUIDs)

		for _, uid := range claimUIDs {
			rec := st.Claims[uid]
			if rec == nil {
				cleanups[uid] = "状态条目缺少 claim 对象"
				continue
			}
			claim, err := p.cfg.KubeClient.GetResourceClaim(ctx, rec.Namespace, rec.Name)
			if err != nil {
				if apierrors.IsNotFound(err) {
					cleanups[uid] = fmt.Sprintf("ResourceClaim %s/%s 已不存在", rec.Namespace, rec.Name)
					continue
				}
				logger.Error(err, "Reconcile：获取 ResourceClaim 失败；跳过剩余 claim 检查",
					"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", uid)
				break
			}
			if claim == nil || string(claim.UID) != uid {
				cleanups[uid] = fmt.Sprintf("ResourceClaim %s/%s 已被替换或删除", rec.Namespace, rec.Name)
				continue
			}
			claimLog := p.logForClaim(ctx, claim)
			if claim.Status.Allocation == nil {
				cleanups[uid] = "ResourceClaim 已不再处于已分配状态"
				continue
			}
			if len(p.driverResults(claim)) == 0 {
				cleanups[uid] = "ResourceClaim 没有分配给本驱动的结果"
				continue
			}
			sel, err := p.selectLocalPods(ctx, claim)
			if err != nil {
				claimLog.Error(err, "Reconcile：解析预留 pod 失败；跳过剩余 claim 检查")
				break
			}
			if sel.PodGroup {
				cleanups[uid] = "ResourceClaim reservedFor 包含不支持的 podgroup 引用"
				continue
			}
			if len(sel.Pods) == 0 {
				cleanups[uid] = "本节点上已无预留的 pod：" + noLocalPodsError(claim, p.cfg.NodeName, sel).Error()
				continue
			}
			activeSet := make(map[string]bool, len(sel.Pods))
			for _, pod := range sel.Pods {
				activeSet[pod] = true
			}
			hasExtra := false
			for _, pod := range rec.Pods {
				if !activeSet[pod] {
					hasExtra = true
					break
				}
			}
			if hasExtra {
				partials[uid] = append([]string(nil), sel.Pods...)
			}
			recSet := make(map[string]bool, len(rec.Pods))
			for _, pod := range rec.Pods {
				recSet[pod] = true
			}
			for _, pod := range sel.Pods {
				if !recSet[pod] {
					additions[uid] = append(additions[uid], pod)
				}
			}
		}
	}

	// Apply cleanups and partial pod removals under the state lock.
	lk2, err := p.lockState()
	if err != nil {
		logger.Error(err, "Reconcile：为更新锁定状态失败")
		return
	}
	st2, _, loadErr := p.loadStateLocked()
	if loadErr != nil {
		_ = lk2.release()
		logger.Error(loadErr, "Reconcile：为更新重新加载状态失败")
		return
	}
	stateChanged := false
	cleanupUIDs := make([]string, 0, len(cleanups))
	for uid := range cleanups {
		cleanupUIDs = append(cleanupUIDs, uid)
	}
	sort.Strings(cleanupUIDs)
	for _, uid := range cleanupUIDs {
		rec, ok := st2.Claims[uid]
		if !ok {
			continue
		}
		reason := cleanups[uid]
		if err := p.unregisterPodsForClaim(ctx, uid, rec.Pods); err != nil {
			logger.Error(err, "Reconcile：注销过期 claim 的 pod 失败；保留状态",
				"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", uid, "reason", reason)
			continue
		}
		pods := append([]string(nil), rec.Pods...)
		st2.deleteClaim(uid)
		stateChanged = true
		logger.Info("Reconcile：已清理过期 claim",
			"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", uid,
			"reason", reason, "pods", pods)
	}

	partialUIDs := make([]string, 0, len(partials))
	for uid := range partials {
		partialUIDs = append(partialUIDs, uid)
	}
	sort.Strings(partialUIDs)
	for _, uid := range partialUIDs {
		rec, ok := st2.Claims[uid]
		if !ok {
			continue
		}
		activeSet := make(map[string]bool, len(partials[uid]))
		for _, pod := range partials[uid] {
			activeSet[pod] = true
		}
		var extra []string
		var remaining []string
		for _, pod := range rec.Pods {
			if activeSet[pod] {
				remaining = append(remaining, pod)
			} else {
				extra = append(extra, pod)
			}
		}
		if len(extra) == 0 {
			continue
		}
		if err := p.unregisterPodsForClaim(ctx, uid, extra); err != nil {
			logger.Error(err, "Reconcile：注销过期 pod 预留失败；保留 claim 状态",
				"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", uid, "pods", extra)
			continue
		}
		rec.Pods = remaining
		st2.rebuildPods()
		stateChanged = true
		logger.Info("Reconcile：已从 claim 移除过期 pod 登记",
			"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", uid,
			"removedPods", extra, "remainingPods", remaining)
	}

	addUIDs := make([]string, 0, len(additions))
	for uid := range additions {
		addUIDs = append(addUIDs, uid)
	}
	sort.Strings(addUIDs)
	for _, uid := range addUIDs {
		rec, ok := st2.Claims[uid]
		if !ok {
			continue
		}
		recSet := make(map[string]bool, len(rec.Pods))
		for _, pod := range rec.Pods {
			recSet[pod] = true
		}
		for _, pod := range additions[uid] {
			if recSet[pod] {
				continue
			}
			if err := p.agentRegister(ctx, pod, uid); err != nil {
				logger.Error(err, "Reconcile：为已 Prepare 的 claim 登记新预留的本地 pod 失败",
					"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", uid, "podUID", pod)
				continue
			}
			rec.Pods = append(rec.Pods, pod)
			recSet[pod] = true
			stateChanged = true
			logger.Info("Reconcile：已为已 Prepare 的 claim 登记新预留的本地 pod",
				"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", uid, "podUID", pod)
		}
		rec.Pods = sortedUniqueStrings(rec.Pods)
		st2.rebuildPods()
	}

	var persistErr error
	if stateChanged {
		if err := p.writeStateLocked(st2); err != nil {
			persistErr = err
			logger.Error(err, "Reconcile：持久化状态更新失败")
		}
	}
	if persistErr == nil {
		if len(st2.Claims) == 0 {
			if err := cdi.Remove(p.cfg.CDIDir); err != nil {
				logger.Error(err, "Reconcile：移除孤立的 CDI spec 失败", "cdiDir", p.cfg.CDIDir)
			}
		} else {
			hostRes := p.host.Check()
			if hostRes.OK {
				if _, err := cdi.Ensure(p.cfg.CDIDir, hostRes.InputGID); err != nil {
					logger.Error(err, "Reconcile：确保 CDI spec 失败", "cdiDir", p.cfg.CDIDir)
				}
			} else {
				logger.Info("Reconcile：宿主前提不满足；无法校验 CDI spec", "reasons", hostRes.Reasons)
			}
		}
	}
	if rerr := lk2.release(); rerr != nil {
		logger.Error(rerr, "Reconcile：释放状态锁失败")
	}

	p.reconcileAgentPairs(ctx)
}

type agentPair struct {
	podUID   string
	claimUID string
}

func sortAgentPairs(pairs []agentPair) {
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].claimUID != pairs[j].claimUID {
			return pairs[i].claimUID < pairs[j].claimUID
		}
		return pairs[i].podUID < pairs[j].podUID
	})
}

// reconcileAgentPairs synchronizes the agent's registrations with
// plugin-state.json in both directions: stale (pod, claim) pairs are removed,
// and desired pairs missing from the agent (for example after agent-state.json
// was lost or corrupted and ReconcileMap cleared the BPF pods map) are
// registered again.
func (p *Plugin) reconcileAgentPairs(ctx context.Context) {
	logger := p.log(ctx)
	status, err := p.agentStatus(ctx)
	if err != nil {
		logger.Error(err, "Reconcile：为同步 agent 登记查询 agent 状态失败")
		return
	}

	actual := make(map[agentPair]struct{})
	for podUID, claims := range status.RegisteredPods {
		if podUID == "" {
			continue
		}
		for _, claimUID := range claims {
			if claimUID == "" {
				continue
			}
			actual[agentPair{podUID: podUID, claimUID: claimUID}] = struct{}{}
		}
	}

	lk, err := p.lockState()
	if err != nil {
		logger.Error(err, "Reconcile：为同步 agent (pod, claim) 对锁定状态失败")
		return
	}
	defer func() {
		if rerr := lk.release(); rerr != nil {
			logger.Error(rerr, "Reconcile：同步 agent (pod, claim) 对后释放状态锁失败")
		}
	}()
	st, _, err := p.loadStateLocked()
	if err != nil {
		logger.Error(err, "Reconcile：为同步 agent (pod, claim) 对加载状态失败")
		return
	}

	desired := make(map[agentPair]struct{})
	for claimUID, rec := range st.Claims {
		if rec == nil || claimUID == "" {
			continue
		}
		for _, podUID := range rec.Pods {
			if podUID == "" {
				continue
			}
			desired[agentPair{podUID: podUID, claimUID: claimUID}] = struct{}{}
		}
	}

	var stale, missing []agentPair
	for pair := range actual {
		if _, ok := desired[pair]; !ok {
			stale = append(stale, pair)
		}
	}
	for pair := range desired {
		if _, ok := actual[pair]; !ok {
			missing = append(missing, pair)
		}
	}
	sortAgentPairs(stale)
	sortAgentPairs(missing)

	for _, pair := range stale {
		if err := p.agentUnregister(ctx, pair.podUID, pair.claimUID); err != nil {
			logger.Error(err, "Reconcile：注销过期的 agent (pod, claim) 对失败",
				"podUID", pair.podUID, "claimUID", pair.claimUID)
			continue
		}
		logger.Info("Reconcile：已清理过期的 agent 登记",
			"podUID", pair.podUID, "claimUID", pair.claimUID)
	}
	for _, pair := range missing {
		if err := p.agentRegister(ctx, pair.podUID, pair.claimUID); err != nil {
			logger.Error(err, "Reconcile：恢复缺失的 agent (pod, claim) 登记失败",
				"podUID", pair.podUID, "claimUID", pair.claimUID)
			continue
		}
		logger.Info("Reconcile：已恢复缺失的 agent 登记",
			"podUID", pair.podUID, "claimUID", pair.claimUID)
	}
}
