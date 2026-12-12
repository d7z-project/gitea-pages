package script

import (
	"log/slog"
	"math"
	"runtime/debug"
	"runtime/metrics"
)

type pressureMonitor struct {
	samples   [2]metrics.Sample
	limit     int64
	high, low int
}

func (m *pressureMonitor) enabled() bool {
	m.limit = debug.SetMemoryLimit(-1)
	m.samples[0].Name = "/memory/classes/total:bytes"
	m.samples[1].Name = "/memory/classes/heap/released:bytes"
	return m.limit > 0 && m.limit < math.MaxInt64
}

func (m *pressureMonitor) read() uint64 {
	metrics.Read(m.samples[:])
	return m.samples[0].Value.Uint64() - m.samples[1].Value.Uint64()
}

func (m *pressureMonitor) observe(u *usage, used uint64) {
	ratio := float64(used) / float64(m.limit)
	if ratio > 0.9 {
		m.high++
	} else {
		m.high = 0
	}
	if ratio < 0.8 {
		m.low++
	} else {
		m.low = 0
	}
	if m.high == 3 && !u.pressure.Swap(true) {
		slog.Warn("script memory pressure", "used", used, "limit", m.limit)
	} else if m.low == 5 && u.pressure.Swap(false) {
		slog.Info("script memory pressure cleared", "used", used)
	}
}

type Stats struct {
	Instances      int            `json:"instances"`
	Engines        map[string]int `json:"engines"`
	Pending        int            `json:"pending_activation"`
	Background     int            `json:"background"`
	Idle           int            `json:"idle"`
	Draining       int            `json:"draining"`
	Requests       int64          `json:"requests"`
	Streams        int64          `json:"streams"`
	ShortTasks     int64          `json:"short_tasks"`
	LongTasks      int64          `json:"long_tasks"`
	InflightBytes  int64          `json:"inflight_bytes"`
	Rejected       int64          `json:"rejected"`
	MemoryPressure bool           `json:"memory_pressure"`
}

func (p *Pool) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	u := &p.usage
	st := Stats{
		Instances: len(p.instances), Engines: make(map[string]int), Pending: len(p.pending),
		Requests: u.requests.Load(), Streams: u.streams.Load(), ShortTasks: u.short.Load(), LongTasks: u.long.Load(),
		InflightBytes: u.bytes.Load(), Rejected: u.rejected.Load(), MemoryPressure: u.pressure.Load(),
	}
	for inst, s := range p.instances {
		st.Engines[s.host.Runtime]++
		switch {
		case s.retired || inst.ctx.Err() != nil:
			st.Draining++
		case inst.background:
			st.Background++
		case s.evictableLocked(inst):
			st.Idle++
		}
	}
	return st
}
