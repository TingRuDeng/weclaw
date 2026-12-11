package ilink

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

type syncData struct {
	GetUpdatesBuf string `json:"get_updates_buf"`
}

// loadBuf 同时恢复内存拉取游标与持久化提交游标，二者在启动时都从磁盘快照开始。
func (m *Monitor) loadBuf() {
	data, err := os.ReadFile(m.bufPath)
	if err != nil {
		return
	}
	var state syncData
	if json.Unmarshal(data, &state) != nil {
		return
	}
	m.stateMu.Lock()
	m.fetchBuf = state.GetUpdatesBuf
	m.committedBuf = state.GetUpdatesBuf
	m.stateMu.Unlock()
	if state.GetUpdatesBuf != "" {
		log.Printf("[monitor] loaded sync buf from %s", m.bufPath)
	}
}

// commitReadyLocked 按批次顺序提交连续已接管前缀。调用方必须持有 stateMu；
// 每个游标单独原子落盘，失败时保留未提交批次并返回错误。
func (m *Monitor) commitReadyLocked() error {
	for len(m.pendingBatches) > 0 && m.pendingBatches[0].remaining <= 0 {
		batch := m.pendingBatches[0]
		if err := m.persistCommittedLocked(batch.buf); err != nil {
			return fmt.Errorf("persist committed sync buf %q: %w", batch.buf, err)
		}
		m.committedBuf = batch.buf
		m.pendingBatches = m.pendingBatches[1:]
	}
	return nil
}

// acceptPendingBatch 标记批次内一条有效消息已被业务接管；调用方只需保证每条消息
// 最多调用一次。批次计数归零后尝试提交连续前缀，返回落盘错误供上层中止轮询。
func (m *Monitor) acceptPendingBatch(batch *pendingCursorBatch) error {
	if batch == nil || !batch.tracked {
		return nil
	}
	m.stateMu.Lock()
	if batch.remaining > 0 {
		batch.remaining--
	}
	var err error
	if batch.remaining == 0 {
		err = m.commitReadyLocked()
	}
	m.stateMu.Unlock()
	return err
}

// persistCommittedLocked 通过同目录原子替换写入提交游标。调用方必须持有 stateMu；
// persistHook 非空时完全替代真实文件写入，供确定性测试注入失败或观察顺序。
func (m *Monitor) persistCommittedLocked(buf string) error {
	if m.persistHook != nil {
		return m.persistHook(buf)
	}
	dir := filepath.Dir(m.bufPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create sync buf dir: %w", err)
	}
	data, err := json.Marshal(syncData{GetUpdatesBuf: buf})
	if err != nil {
		return err
	}
	if err := writeSyncData(m.bufPath, data); err != nil {
		return fmt.Errorf("write sync buf: %w", err)
	}
	return nil
}

// writeSyncData 通过同目录原子替换，避免异常退出留下截断的游标文件。
func writeSyncData(path string, data []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".sync-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}
