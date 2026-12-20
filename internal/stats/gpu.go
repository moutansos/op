package stats

import (
	"time"

	"github.com/moutansos/op/internal/domain"
)

// The collector lock serializes start/latest. Only one probe may be in flight,
// even if a driver read hangs. Never wait for it or tie its lifetime to one
// stats request, which may finish before the first sample is available.
type gpuSampler struct {
	collect func() []domain.GPUStats
	pending chan []domain.GPUStats
	started time.Time
	last    []domain.GPUStats
}

func (s *gpuSampler) start(now time.Time) {
	s.receive()
	if s.collect == nil || s.pending != nil || now.Sub(s.started) < time.Second {
		return
	}
	ch := make(chan []domain.GPUStats, 1)
	s.pending, s.started = ch, now
	go func() { ch <- s.collect() }()
}

func (s *gpuSampler) receive() {
	select {
	case s.last = <-s.pending:
		s.pending = nil
	default:
	}
}

func (s *gpuSampler) latest(now time.Time) []domain.GPUStats {
	s.receive()
	if len(s.last) == 0 || now.Sub(s.last[0].CapturedAt) > 15*time.Second {
		return nil
	}
	return domain.CloneGPUs(s.last)
}
