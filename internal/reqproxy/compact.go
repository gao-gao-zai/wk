// 槽位整合与全量重分配（"重新分配槽位"按钮）。
//
// 背景：历史 bug（启动窗口期负载并列 + map 随机序）把账号散出大量
// 同节点重复槽/空槽。Compact 收敛槽位拓扑；ReassignAll 更彻底——
// 保留固定出口和活跃登录，其余账号从当前节点池+规则重新计算分配（受 apn 容量约束），
// 用于规则大改后一键重排。仅在名额允许时复用同一节点上的槽位。
package reqproxy

import (
	"fmt"
	"sort"
	"strings"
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
func (p *Pool) ResetSlots() (pins map[string]string, removeOps []KernelOp) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pins = map[string]string{}
	for uid, b := range p.bindngs {
		if b.PinnedNodeID != "" {
			pins[uid] = b.PinnedNodeID
		}
	}
	return pins, p.keepSlotsLocked(map[string]Binding{}, map[string]*Slot{})
}

// A shared relay may be exchanging an OAuth code. Allow the five-minute
// session plus a final bounded exchange and clock skew before reclaiming it.
const loginBindingGrace = 10 * time.Minute

// Validate every pin before changing any binding. Keep the actual listeners
// and count their occupants when assigning the rest of the roster.
func (p *Pool) prepareReassignment(regions map[string]string) (retained int, removeOps []KernelOp, err error) {
	p.mu.Lock()
	defer func() {
		if e := p.mu.unlockChecked(); e != nil {
			err = e
		}
	}()
	if p.mu.err != nil {
		return 0, nil, p.mu.err
	}
	bindings := map[string]Binding{}
	slots := map[string]*Slot{}
	cutoff := time.Now().Add(-loginBindingGrace)
	for uid, b := range p.bindngs {
		s := p.slots[b.SlotID]
		login := strings.HasPrefix(uid, "codearts-login-")
		if uid == "codearts-login" || (login && !b.Since.After(cutoff)) {
			continue
		}
		if BindingProvider(uid) != provider.WorkBuddy && s != nil {
			regions[uid] = s.Region
		}
		if b.PinnedNodeID == "" && !login {
			continue
		}
		if s == nil || b.SlotID == "" || s.ID != b.SlotID || s.Port <= 0 || p.nodes[s.NodeID] == nil ||
			(b.PinnedNodeID != "" && s.NodeID != b.PinnedNodeID) {
			return 0, nil, fmt.Errorf("账号 %s 的固定节点或登录槽位无效，已取消重分配", uid)
		}
		region, listed := regions[uid]
		if !listed {
			region = s.Region
		}
		if region == "" {
			region = "cn"
		}
		n := *p.nodes[s.NodeID]
		if !p.nodeServesRegionLocked(n, region) ||
			(p.groupResolver != nil && !nodeAllowedGroup(n, p.groupResolver.AllowedProxyGroups(uid))) {
			return 0, nil, fmt.Errorf("账号 %s 的现有出口不符合区域或分组限制，已取消重分配", uid)
		}
		bindings[uid], slots[s.ID] = b, s
		delete(regions, uid)
	}
	return len(bindings), p.keepSlotsLocked(bindings, slots), nil
}

func (p *Pool) keepSlotsLocked(bindings map[string]Binding, slots map[string]*Slot) (removeOps []KernelOp) {
	for id, s := range p.slots {
		if slots[id] == nil {
			removeOps = append(removeOps, KernelOp{Kind: "remove-slot", SlotID: s.ID, Port: s.Port})
		}
	}
	p.slots, p.bindngs = slots, bindings
	p.nextPort = p.portMin // allocPortLocked skips retained slots and live probes.
	p.persistLocked()
	return removeOps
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
