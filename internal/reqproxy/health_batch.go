package reqproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// Keep both kernel work and health writebacks bounded. A batch opens one
// authoritative transaction, rather than one full-state transaction per node.
const (
	healthConcurrency = 4
	healthBatchSize   = 16
)

type healthProbeTarget struct {
	node     Node
	identity []byte
	port     int // local-only fallback, never populated from shared slots
}

type healthProbeResult struct {
	target    healthProbeTarget
	started   time.Time
	checked   time.Time
	latency   int64
	err       error
	completed bool
}

// healthTargets captures an isolated definition and its identity under one
// authority transaction. In shared mode a slot's Port belongs to no particular
// process, so it must never be used as a listener address here.
func (p *Pool) healthTargets() (targets []healthProbeTarget, err error) {
	p.mu.Lock()
	defer func() {
		if e := p.mu.unlockChecked(); e != nil {
			targets, err = nil, e
		}
	}()
	if p.mu.err != nil {
		return nil, p.mu.err
	}
	ports := map[string]int{}
	if p.mu.shared == nil {
		for _, slot := range p.slots {
			if slot.Port > 0 {
				ports[slot.NodeID] = slot.Port
			}
		}
	}
	targets = make([]healthProbeTarget, 0, len(p.nodes))
	for _, node := range p.nodes {
		raw, err := json.Marshal(node.NodeSpec)
		if err != nil {
			return nil, err
		}
		var spec NodeSpec
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, err
		}
		spec.Raw = node.Raw
		targets = append(targets, healthProbeTarget{node: Node{NodeSpec: spec, Probed: node.Probed}, identity: raw, port: ports[node.ID]})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].node.ID < targets[j].node.ID })
	return targets, nil
}

// markHealthBatch checks the current authority before applying each result.
// Subscription refresh/removal and newer manual/TTFB observations must win
// over delayed batch results. The health fields and three-failure cooldown
// policy match MarkProbed; format and coordination ownership are unchanged.
func (p *Pool) markHealthBatch(results []healthProbeResult) (err error) {
	any := false
	for _, result := range results {
		any = any || result.completed
	}
	if !any {
		return nil
	}
	p.mu.Lock()
	defer func() { err = p.mu.unlockChecked() }()
	if p.mu.err != nil {
		return p.mu.err
	}
	for _, result := range results {
		if !result.completed {
			continue
		}
		node := p.nodes[result.target.node.ID]
		if node == nil {
			continue
		}
		raw, err := json.Marshal(node.NodeSpec)
		if err != nil || !bytes.Equal(raw, result.target.identity) {
			continue
		}
		prior := p.store.st.Health[node.ID]
		if prior != nil && (prior.CheckedAt.After(result.started) || prior.TTFBChecked.After(result.started)) {
			continue
		}
		p.markProbedLocked(node.ID, result.latency, result.err, result.checked)
	}
	return nil
}

// In shared mode healthTempPort leases a dedicated slot, even when a production
// slot already points at this node. Production slots can be retargeted while a
// HEAD is in flight; using one could attribute another node's health to this
// result. Shared mode allocates only process-local ports and takes no pool
// transaction per node. The independent lease also isolates concurrent manual
// single-node probes, and release is idempotent.
func (m *Manager) healthTempPort(node NodeSpec, region string) (int, func(), error) {
	// Local installations may have every configured port in use. Preserve
	// their existing slot reuse and never penalize a node for port exhaustion.
	if m.store.mu.shared == nil {
		return m.TempPort(node, region)
	}
	if err := m.SharedError(); err != nil {
		return 0, nil, err
	}
	if m.kernel == nil {
		return 0, nil, fmt.Errorf("内核未启用")
	}
	return m.openProbeSlot(node)
}
