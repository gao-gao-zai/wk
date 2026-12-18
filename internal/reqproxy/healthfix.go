// HealthFixup：测速后的槽位修正。
//
// 启动窗口期允许未测速节点被分配（否则启用模块后到首轮测速前分配不到
// 任何节点）。代价是可能押错节点——测速轮完成后把指向"确认是坏的"
// （不健康或超延迟上限）节点的槽位迁走，端口不变。
package reqproxy

import (
	"fmt"
)

// fixupUnhealthySlots 测速轮结束后：指向坏节点的槽位换指向。
// 迁移保持端口不变（账号零感知）；无替代节点时保留原状（下轮再试）。
func (m *Manager) fixupUnhealthySlots() int {
	if m.kernel == nil {
		return 0
	}
	// Classify all healthy slots in one read. Only actual moves need a
	// separate transaction, with a fresh check immediately before mutation.
	var bad []Slot
	m.store.View(func(st *State) {
		for _, slot := range st.Slots {
			if slot.NodeID != "" && needsHealthFix(st, slot.NodeID) {
				bad = append(bad, slot)
			}
		}
	})
	if m.SharedError() != nil {
		return 0
	}
	fixed := 0
	for _, s := range bad {
		p := m.pool
		p.mu.Lock()
		var op *KernelOp
		if slot := p.slots[s.ID]; p.mu.err == nil && slot != nil && slot.NodeID == s.NodeID && needsHealthFix(p.store.st, slot.NodeID) {
			op, _ = p.retargetLocked(slot.ID, slot.Region)
		}
		if p.mu.unlockChecked() != nil {
			break
		}
		if op == nil || m.applyKernelOp(*op) != nil {
			continue
		}
		fixed++
		m.emit("slot-switch", fmt.Sprintf("槽位 %s 从坏节点 %s 迁移到 %s（端口不变）", s.ID, s.NodeID, op.NodeSpec.Name))
	}
	return fixed
}

func needsHealthFix(st *State, nodeID string) bool {
	h := st.Health[nodeID]
	return h != nil && (h.Unhealthy || st.Rules.MaxLatencyMs > 0 && latencyOverLimit(h, st.Rules))
}
