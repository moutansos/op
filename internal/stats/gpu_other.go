//go:build !linux

package stats

import "github.com/moutansos/op/internal/domain"

func newGPUCollector() func() []domain.GPUStats { return nil }
