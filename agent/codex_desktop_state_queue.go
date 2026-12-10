package agent

// queuePatchSetLocked 有界保存断档 patch，并确保每个 thread 只触发一次基线请求。
func (s *codexDesktopStateStore) queuePatchSetLocked(spec codexDesktopPatchSetSpec) (codexDesktopStateUpdate, bool, codexDesktopSnapshotTarget, uint64) {
	queue := s.queued[spec.threadID]
	queuedCount := countCodexDesktopQueuedPatches(queue)
	withinPatchLimit := queuedCount+len(spec.patches) <= codexDesktopMaxQueuedPatches
	if withinPatchLimit && len(queue) < codexDesktopMaxQueuedPatches {
		queue = append(queue, codexDesktopQueuedPatchSet{
			epoch: spec.epoch, baseRevision: spec.baseRevision, revision: spec.revision,
			patches: cloneCodexDesktopPatches(spec.patches),
		})
		s.queued[spec.threadID] = queue
	}
	// needsSnapshot 记录同一连接 epoch 的最大目标 revision；旧 epoch 的目标
	// 必须被新连接的 gap 替换，不能被旧请求继续占用。
	target := codexDesktopSnapshotTarget{epoch: spec.epoch, revision: spec.revision}
	if previous, ok := s.needsSnapshot[spec.threadID]; ok && previous.epoch == spec.epoch {
		target.revision = previous.revision
		if spec.revision > target.revision {
			target.revision = spec.revision
		}
	}
	s.needsSnapshot[spec.threadID] = target
	inFlight, hasInFlight := s.snapshotRequests[spec.threadID]
	shouldRequest := s.requestSnapshot != nil && (!hasInFlight || inFlight.epoch != spec.epoch)
	var token uint64
	if shouldRequest {
		s.snapshotSeq++
		token = s.snapshotSeq
		s.snapshotRequests[spec.threadID] = codexDesktopSnapshotRequest{
			token: token, epoch: spec.epoch, revision: target.revision,
		}
	}
	current := s.threads[spec.threadID]
	return codexDesktopStateUpdate{
		Snapshot: cloneCodexDesktopSnapshot(current), NeedsSnapshot: true,
	}, shouldRequest, target, token
}

// completeSnapshotRequest 结束一次异步 snapshot 请求。失败或取消时只清理
// 不高于本次请求 revision 的目标，避免抹掉请求期间出现的更高 revision。
func (s *codexDesktopStateStore) completeSnapshotRequest(
	threadID string,
	epoch uint64,
	token uint64,
	requestedRevision uint64,
	failed bool,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.snapshotRequests[threadID]
	if !ok || current.token != token || current.epoch != epoch {
		return
	}
	delete(s.snapshotRequests, threadID)
	if !failed {
		// 成功路径由 applySnapshot 按快照 revision 删除目标。
		return
	}
	if target, ok := s.needsSnapshot[threadID]; ok && target.epoch == epoch && target.revision <= requestedRevision {
		delete(s.needsSnapshot, threadID)
	}
}

// invalidateSnapshotRequests 在断连时失效指定 epoch 的在途请求，
// 保证重连后的首个 gap 能立刻发起新补拉。
func (s *codexDesktopStateStore) invalidateSnapshotRequests(epoch uint64) {
	if epoch == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for threadID, request := range s.snapshotRequests {
		if request.epoch == epoch {
			delete(s.snapshotRequests, threadID)
		}
	}
}

// countCodexDesktopQueuedPatches 计算队列中的实际 patch 条数。
func countCodexDesktopQueuedPatches(queue []codexDesktopQueuedPatchSet) int {
	total := 0
	for _, patchSet := range queue {
		total += len(patchSet.patches)
	}
	return total
}

// replayQueuedLocked 在 snapshot 后只重放严格连续的同代次 patch。
func (s *codexDesktopStateStore) replayQueuedLocked(threadID string) ([]*codexTurnEvent, error) {
	queue := s.queued[threadID]
	current := s.threads[threadID]
	remaining := queue[:0]
	var events []*codexTurnEvent
	for _, queued := range queue {
		if queued.epoch != current.ConnectionEpoch || queued.revision <= current.Revision {
			continue
		}
		if queued.baseRevision != current.Revision {
			remaining = append(remaining, queued)
			continue
		}
		next, err := applyCodexDesktopPatches(current.Raw, queued.patches)
		if err != nil {
			s.queued[threadID] = append(remaining, queued)
			return events, err
		}
		if err := validateCodexDesktopRawThreadID(threadID, next); err != nil {
			s.queued[threadID] = append(remaining, queued)
			return events, err
		}
		spec := codexDesktopSnapshotSpec{
			threadID: threadID, epoch: queued.epoch, revision: queued.revision, raw: next,
		}
		var projected []*codexTurnEvent
		current, projected = buildCodexDesktopSnapshot(spec, s.now(), &current.projection)
		s.attachQueuedFollowUpsLocked(&current)
		events = append(events, projected...)
		s.threads[threadID] = current
	}
	s.storeRemainingPatches(threadID, remaining)
	s.evictIdleLocked(threadID)
	return events, nil
}

// storeRemainingPatches 删除空队列，避免为已恢复 thread 保留无效状态。
func (s *codexDesktopStateStore) storeRemainingPatches(threadID string, remaining []codexDesktopQueuedPatchSet) {
	if len(remaining) == 0 {
		delete(s.queued, threadID)
		return
	}
	s.queued[threadID] = remaining
}
