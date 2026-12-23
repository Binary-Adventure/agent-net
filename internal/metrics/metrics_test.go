package metrics

import (
	"sync"
	"testing"
	"time"
)

func TestCountersAndTimings(t *testing.T) {
	r := New()
	r.Inc("a")
	r.Inc("a")
	r.Add("a", 3)
	r.Add("b", 5)
	r.Observe("lat", 10*time.Millisecond)
	r.Observe("lat", 30*time.Millisecond)

	s := r.Snapshot()
	if s.Counters["a"] != 5 || s.Counters["b"] != 5 {
		t.Fatalf("counters = %v", s.Counters)
	}
	tm := s.Timings["lat"]
	if tm.Count != 2 || tm.TotalMS != 40 || tm.MaxMS != 30 || tm.AvgMS != 20 {
		t.Fatalf("timing = %+v", tm)
	}

	// Snapshot is a copy: later mutations do not leak into it.
	r.Inc("a")
	r.Observe("lat", 100*time.Millisecond)
	if s.Counters["a"] != 5 || s.Timings["lat"].Count != 2 {
		t.Fatalf("snapshot mutated: %+v", s)
	}
}

func TestRegistryConcurrent(t *testing.T) {
	r := New()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				r.Inc("c")
				r.Add("c", 2)
				r.Observe("t", time.Millisecond)
				_ = r.Snapshot()
			}
		}()
	}
	wg.Wait()
	s := r.Snapshot()
	if s.Counters["c"] != 16*100*3 {
		t.Fatalf("count = %d", s.Counters["c"])
	}
	if tm := s.Timings["t"]; tm.Count != 1600 || tm.TotalMS != 1600 {
		t.Fatalf("timing = %+v", tm)
	}
}
