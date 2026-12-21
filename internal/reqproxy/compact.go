// 槽位整合与全量重分配（"重新分配槽位"按钮）。
//
// 背景：历史 bug（启动窗口期负载并列 + map 随机序）把账号散出大量
// 同节点重复槽/空槽。Compact 收敛槽位拓扑；ReassignAll 更彻底——
// 解绑全部账号后从当前节点池+规则重新计算分配（受 apn 容量约束），
// 用于规则大改后一键重排。仅在名额允许时复用同一节点上的槽位。
package reqproxy

import (
	"sort"
	"time"

	"workbuddy2api/internal/provider"
)

// CompactSlots packs accounts into existing slots for the same node and region.
// Prefer fuller slots, preserve pins, and never remove a slot with an occupant.
func (p *Pool) CompactSlots() (merged int, removed int, addOps []KernelOp, removeOps []KernelOp) {
	p.mu.Lock()
	defer p.mu.Unlock()

	groups := map[[2]string][]*Slot{}
	bySlot := map[string][]string{}
	for uid, b := range p.bindngs {
		bySlot[b.SlotID] = append(bySlot[b.SlotID], uid)
	}
	for _, s := range p.slots {
		if s.NodeID != "" {
			k := [2]string{s.NodeID, s.Region}
			groups[k] = append(groups[k], s)
		}
	}
	occupancy := p.occupancyLocked()
	for _, slots := range groups {
		sort.Slice(slots, func(i, j int) bool {
			a, b := slots[i].ID, slots[j].ID
			if len(bySlot[a]) != len(bySlot[b]) {
				return len(bySlot[a]) > len(bySlot[b])
			}
			return a < b
		})
		var kept []*Slot
		for _, s := range slots {
			sort.Strings(bySlot[s.ID])
			remaining := len(bySlot[s.ID])
			for _, uid := range bySlot[s.ID] {
				for _, dst := range kept {
					if !occupancy.available(dst.ID, uid, 0) {
						continue
					}
					b := p.bindngs[uid]
					b.SlotID, b.Since = dst.ID, time.Now()
					p.bindngs[uid] = b
					occupancy.move(uid, s.ID, dst.ID)
					merged++
					remaining--
					break
				}
			}
			if remaining > 0 {
				kept = append(kept, s)
				continue
			}
			delete(p.slots, s.ID)
			removed++
			removeOps = append(removeOps, KernelOp{Kind: "remove-slot", SlotID: s.ID, Port: s.Port})
		}
	}

	if removed > 0 || merged > 0 {
		p.persistLocked()
	}
	return merged, removed, addOps, removeOps
}

// ResetSlots 清空全部槽位与绑定（PinnedNodeID 保留在返回的 uid→pin 映射里）。
// 返回需内核执行的 remove 操作（释放端口）。全量重分配的第一步。
func (p *Pool) ResetSlots() (pins map[string]string, removeOps []KernelOp) {
	return p.resetSlots(nil)
}

// The prewarm source contains only WorkBuddy accounts. Capture other providers'
// existing regions before clearing the bindings in this same transaction.
func (p *Pool) resetSlots(regions map[string]string) (pins map[string]string, removeOps []KernelOp) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pins = map[string]string{}
	for uid, b := range p.bindngs {
		if b.PinnedNodeID != "" {
			pins[uid] = b.PinnedNodeID
		}
		if regions != nil && BindingProvider(uid) != provider.WorkBuddy {
			if s := p.slots[b.SlotID]; s != nil {
				regions[uid] = s.Region
			}
		}
	}
	for _, s := range p.slots {
		removeOps = append(removeOps, KernelOp{Kind: "remove-slot", SlotID: s.ID, Port: s.Port})
	}
	p.slots = map[string]*Slot{}
	p.bindngs = map[string]Binding{}
	p.nextPort = p.portMin // 端口从头分配（内核 remove 后即释放）
	// 测速占用的端口不在这次清空范围内（内核 probe 槽还活着），保留登记，
	// 否则从头分配会把正在测速的端口再发出去。
	p.persistLocked()
	return pins, removeOps
}

// EmptySlots 零账号槽位清单（回收用）。
func (p *Pool) EmptySlots() []Slot {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Slot
	for _, s := range p.slots {
		if p.slotCountLocked(s.ID) == 0 {
			out = append(out, *s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// RemoveSlotRecord 删槽位记录（内核已 RemoveSlot 后调）。
func (p *Pool) RemoveSlotRecord(slotID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.slots[slotID]; ok {
		delete(p.slots, slotID)
		p.persistLocked()
	}
}

// sortSlotsByID 输出稳定排序用。
func sortSlotsByID(slots []*Slot) {
	sort.Slice(slots, func(i, j int) bool { return slots[i].ID < slots[j].ID })
}
