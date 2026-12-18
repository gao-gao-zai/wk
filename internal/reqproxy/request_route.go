package reqproxy

import (
	"encoding/json"
	"errors"
)

// requestProxyRoute is captured while holding the authority. Kernel work uses
// its independent node copy after the transaction has successfully completed.
type requestProxyRoute struct {
	port   int
	op     *KernelOp
	slot   Slot
	node   NodeSpec
	target string
}

func (m *Manager) selectRequestProxy(uid, region string) (route requestProxyRoute, err error) {
	p := m.pool
	p.mu.Lock()
	defer func() {
		if commitErr := p.mu.unlockChecked(); commitErr != nil {
			route = requestProxyRoute{}
			err = commitErr
		}
	}()
	if p.mu.err != nil {
		return requestProxyRoute{}, p.mu.err
	}
	if !p.store.st.Enabled {
		return requestProxyRoute{}, nil
	}
	route.port, route.op, err = p.assignLocked(uid, region)
	if err != nil || route.port == 0 {
		return route, err
	}
	binding, ok := p.bindngs[uid]
	if !ok || p.slots[binding.SlotID] == nil {
		return requestProxyRoute{}, ErrNoNode
	}
	route.slot = *p.slots[binding.SlotID]
	node := p.nodes[route.slot.NodeID]
	if node == nil {
		return requestProxyRoute{}, ErrNoNode
	}
	// NodeSpec.Spec is a map. A shallow copy would let later pool mutations
	// alter the local kernel target after selection has released its lock.
	raw, copyErr := json.Marshal(node.NodeSpec)
	if copyErr != nil || json.Unmarshal(raw, &route.node) != nil {
		return requestProxyRoute{}, errors.New("invalid proxy node configuration")
	}
	route.node.Raw = node.Raw
	route.target = string(raw)
	if route.op != nil {
		route.op.NodeSpec = route.node
	}
	return route, nil
}

func (m *Manager) countSelectedRequest(uid string, route requestProxyRoute) error {
	p := m.pool
	// No shared transaction: only local counters are written here. This must
	// never serve as a cached permission, binding or availability decision.
	p.mu.local.Lock()
	defer p.mu.local.Unlock()
	if p.mu.err != nil {
		return p.mu.err
	}
	if !p.matchesRouteLocked(uid, route.slot.ID, route.node.ID, route.target) {
		return ErrNoNode
	}
	p.countRequestLocked(uid)
	return nil
}

// A newer local observation can veto a selection, never grant one. Compare
// the entire definition because a subscription may reuse the same node ID.
func (p *Pool) matchesRouteLocked(uid, slotID, nodeID, target string) bool {
	b, ok := p.bindngs[uid]
	slot, n := p.slots[slotID], p.nodes[nodeID]
	if !p.store.st.Enabled || !ok || b.SlotID != slotID || slot == nil || slot.NodeID != nodeID || n == nil {
		return false
	}
	raw, err := json.Marshal(n.NodeSpec)
	return err == nil && string(raw) == target
}

// Keep the kernel -> local lock order used by UnbindAccount. Never hold a
// database transaction while installing a listener. Only a cold installation
// or a changed target needs an extra authority read, outside the kernel lock.
func (m *Manager) installRequestRoute(uid string, route requestProxyRoute) (int, error) {
	p := m.pool
	m.kernMu.Lock()
	if !m.kernel.HasSlot(route.slot.ID) || m.localTargets[route.slot.ID] != route.target {
		m.kernMu.Unlock()
		p.mu.Lock()
		if err := p.mu.unlockChecked(); err != nil {
			return 0, err
		}
		m.kernMu.Lock()
	}
	defer m.kernMu.Unlock()
	p.mu.local.Lock()
	err := p.mu.err
	if err == nil && !p.matchesRouteLocked(uid, route.slot.ID, route.node.ID, route.target) {
		err = ErrNoNode
	}
	p.mu.local.Unlock()
	if err != nil {
		return 0, err
	}
	return m.installLocalSlotLocked(route.slot, route.node, route.target)
}
