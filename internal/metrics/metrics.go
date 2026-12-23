package metrics

import (
	"sync"
	"time"
)

type Timing struct {
	Count   int64   `json:"count"`
	TotalMS float64 `json:"total_ms"`
	MaxMS   float64 `json:"max_ms"`
	AvgMS   float64 `json:"avg_ms"`
}

type Snapshot struct {
	Counters map[string]int64  `json:"counters"`
	Timings  map[string]Timing `json:"timings"`
}

type timingAcc struct {
	count   int64
	totalMS float64
	maxMS   float64
}

type Registry struct {
	mu       sync.Mutex
	counters map[string]int64
	timings  map[string]*timingAcc
}

func New() *Registry {
	return &Registry{
		counters: map[string]int64{},
		timings:  map[string]*timingAcc{},
	}
}

func (r *Registry) Inc(name string) {
	r.Add(name, 1)
}

func (r *Registry) Add(name string, delta int64) {
	r.mu.Lock()
	r.counters[name] += delta
	r.mu.Unlock()
}

func (r *Registry) Observe(name string, d time.Duration) {
	ms := float64(d) / float64(time.Millisecond)
	r.mu.Lock()
	acc := r.timings[name]
	if acc == nil {
		acc = &timingAcc{}
		r.timings[name] = acc
	}
	acc.count++
	acc.totalMS += ms
	if ms > acc.maxMS {
		acc.maxMS = ms
	}
	r.mu.Unlock()
}

func (r *Registry) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Snapshot{
		Counters: make(map[string]int64, len(r.counters)),
		Timings:  make(map[string]Timing, len(r.timings)),
	}
	for k, v := range r.counters {
		s.Counters[k] = v
	}
	for k, acc := range r.timings {
		avg := 0.0
		if acc.count > 0 {
			avg = acc.totalMS / float64(acc.count)
		}
		s.Timings[k] = Timing{Count: acc.count, TotalMS: acc.totalMS, MaxMS: acc.maxMS, AvgMS: avg}
	}
	return s
}
