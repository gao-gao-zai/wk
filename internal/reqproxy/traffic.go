package reqproxy

import "encoding/json"

// RouteAtPort captures the node actually selected for a request's local slot.
// Only safe identity fields are returned; protocol credentials stay internal.
func (m *Manager) RouteAtPort(port int) (nodeID, nodeName, groupID, groupName string, ok bool) {
	localSlot, localTarget := "", ""
	shared := m.store.mu.shared != nil
	if shared {
		m.kernMu.Lock()
		for id, localPort := range m.localPorts {
			if localPort == port && m.kernel != nil && m.kernel.HasSlot(id) {
				localSlot, localTarget = id, m.localTargets[id]
				break
			}
		}
		m.kernMu.Unlock()
	}
	p := m.pool
	p.mu.Lock()
	defer func() {
		if p.mu.unlockChecked() != nil {
			nodeID, nodeName, groupID, groupName, ok = "", "", "", "", false
		}
	}()
	if p.mu.err != nil {
		return
	}
	for _, slot := range p.slots {
		if shared && slot.ID != localSlot || !shared && slot.Port != port {
			continue
		}
		if n := p.nodes[slot.NodeID]; n != nil {
			if shared {
				raw, err := json.Marshal(n.NodeSpec)
				if err != nil || localTarget != string(raw) {
					return // Local kernel has not installed this authoritative target.
				}
			}
			nodeID, nodeName, groupID, ok = n.ID, n.Name, n.GroupID, true
			if g := p.store.st.ProxyGroupByID(groupID); g != nil {
				groupName = g.Name
			}
		}
		break
	}
	return
}
