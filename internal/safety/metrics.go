package safety

import (
	"math"
	"sort"
	"sync"
)

const reservoirCap = 2048

// MetricsSnapshot reports thread-safe counters and latency percentiles across Tier-1 Fast Probe and Tier-2 Reasoning Monitor.
type MetricsSnapshot struct {
	TotalEvaluations    uint64  `json:"total_evaluations"`
	Tier1FastAllowCount uint64  `json:"tier1_fast_allow_count"`
	Tier1HardDenyCount  uint64  `json:"tier1_hard_deny_count"`
	Tier2EscalatedCount uint64  `json:"tier2_escalated_count"`
	Tier2AllowCount     uint64  `json:"tier2_allow_count"`
	Tier2ConfirmCount   uint64  `json:"tier2_confirm_count"`
	Tier2DenyCount      uint64  `json:"tier2_deny_count"`
	Tier2FallbackCount  uint64  `json:"tier2_fallback_count"`
	Tier1AvgUs          float64 `json:"tier1_avg_us"`
	Tier1P50Us          float64 `json:"tier1_p50_us"`
	Tier1P99Us          float64 `json:"tier1_p99_us"`
	Tier2AvgMs          float64 `json:"tier2_avg_ms"`
	Tier2P50Ms          float64 `json:"tier2_p50_ms"`
	Tier2P95Ms          float64 `json:"tier2_p95_ms"`
	EndToEndAvgMs       float64 `json:"end_to_end_avg_ms"`
	EndToEndP99Ms       float64 `json:"end_to_end_p99_ms"`
}

type latencyCollector struct {
	mu sync.Mutex

	total          uint64
	tier1Allow     uint64
	tier1Deny      uint64
	tier2Escalated uint64
	tier2Allow     uint64
	tier2Confirm   uint64
	tier2Deny      uint64
	tier2Fallback  uint64

	tier1SumUs float64
	tier2SumMs float64
	e2eSumMs   float64

	tier1Ring [reservoirCap]float64
	tier1Idx  int
	tier1Len  int

	tier2Ring [reservoirCap]float64
	tier2Idx  int
	tier2Len  int

	e2eRing [reservoirCap]float64
	e2eIdx  int
	e2eLen  int
}

func (c *latencyCollector) record(a Assessment) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.total++
	c.tier1SumUs += a.Tier1LatencyUs
	c.e2eSumMs += a.TotalLatencyMs

	c.tier1Ring[c.tier1Idx] = a.Tier1LatencyUs
	c.tier1Idx = (c.tier1Idx + 1) % reservoirCap
	if c.tier1Len < reservoirCap {
		c.tier1Len++
	}

	c.e2eRing[c.e2eIdx] = a.TotalLatencyMs
	c.e2eIdx = (c.e2eIdx + 1) % reservoirCap
	if c.e2eLen < reservoirCap {
		c.e2eLen++
	}

	if !a.Tier2Invoked {
		switch a.Decision {
		case DecisionAllow:
			c.tier1Allow++
		case DecisionDeny:
			c.tier1Deny++
		}
		return
	}

	c.tier2Escalated++
	c.tier2SumMs += a.Tier2LatencyMs
	c.tier2Ring[c.tier2Idx] = a.Tier2LatencyMs
	c.tier2Idx = (c.tier2Idx + 1) % reservoirCap
	if c.tier2Len < reservoirCap {
		c.tier2Len++
	}

	if a.FallbackTriggered {
		c.tier2Fallback++
	}
	switch a.Decision {
	case DecisionAllow:
		c.tier2Allow++
	case DecisionConfirm:
		c.tier2Confirm++
	case DecisionDeny:
		c.tier2Deny++
	}
}

func (c *latencyCollector) snapshot() MetricsSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	snap := MetricsSnapshot{
		TotalEvaluations:    c.total,
		Tier1FastAllowCount: c.tier1Allow,
		Tier1HardDenyCount:  c.tier1Deny,
		Tier2EscalatedCount: c.tier2Escalated,
		Tier2AllowCount:     c.tier2Allow,
		Tier2ConfirmCount:   c.tier2Confirm,
		Tier2DenyCount:      c.tier2Deny,
		Tier2FallbackCount:  c.tier2Fallback,
	}

	if c.total > 0 {
		snap.Tier1AvgUs = round3(c.tier1SumUs / float64(c.total))
		snap.EndToEndAvgMs = round3(c.e2eSumMs / float64(c.total))
		t1Copy := make([]float64, c.tier1Len)
		copy(t1Copy, c.tier1Ring[:c.tier1Len])
		sort.Float64s(t1Copy)
		snap.Tier1P50Us = round3(percentileSorted(t1Copy, 0.50))
		snap.Tier1P99Us = round3(percentileSorted(t1Copy, 0.99))

		e2eCopy := make([]float64, c.e2eLen)
		copy(e2eCopy, c.e2eRing[:c.e2eLen])
		sort.Float64s(e2eCopy)
		snap.EndToEndP99Ms = round3(percentileSorted(e2eCopy, 0.99))
	}

	if c.tier2Escalated > 0 {
		snap.Tier2AvgMs = round3(c.tier2SumMs / float64(c.tier2Escalated))
		t2Copy := make([]float64, c.tier2Len)
		copy(t2Copy, c.tier2Ring[:c.tier2Len])
		sort.Float64s(t2Copy)
		snap.Tier2P50Ms = round3(percentileSorted(t2Copy, 0.50))
		snap.Tier2P95Ms = round3(percentileSorted(t2Copy, 0.95))
	}

	return snap
}

func percentileSorted(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	pos := p * float64(len(sorted)-1)
	idx := int(math.Ceil(pos))
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}
