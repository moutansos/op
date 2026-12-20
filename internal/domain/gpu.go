package domain

import (
	"slices"
	"time"
)

// GPUStats identifies a physical adapter. Memory is in bytes; a nil counter
// means the driver did not report it. Sample time is independent of the CPU.
type GPUStats struct {
	DeviceID             string    `json:"deviceId"`
	Vendor               string    `json:"vendor"`
	Model                string    `json:"model"`
	CapturedAt           time.Time `json:"capturedAt"`
	UtilizationPercent   *float64  `json:"utilizationPercent,omitempty"`
	DedicatedMemoryUsed  *uint64   `json:"dedicatedMemoryUsed,omitempty"`
	DedicatedMemoryTotal *uint64   `json:"dedicatedMemoryTotal,omitempty"`
	SharedMemoryUsed     *uint64   `json:"sharedMemoryUsed,omitempty"`
	SharedMemoryTotal    *uint64   `json:"sharedMemoryTotal,omitempty"`
	TemperatureC         *float64  `json:"temperatureC,omitempty"`
	PowerWatts           *float64  `json:"powerWatts,omitempty"`
}

func CloneGPUs(gpus []GPUStats) []GPUStats {
	result := slices.Clone(gpus)
	for i := range result {
		g := &result[i]
		g.UtilizationPercent = cloneReading(g.UtilizationPercent)
		g.DedicatedMemoryUsed = cloneReading(g.DedicatedMemoryUsed)
		g.DedicatedMemoryTotal = cloneReading(g.DedicatedMemoryTotal)
		g.SharedMemoryUsed = cloneReading(g.SharedMemoryUsed)
		g.SharedMemoryTotal = cloneReading(g.SharedMemoryTotal)
		g.TemperatureC = cloneReading(g.TemperatureC)
		g.PowerWatts = cloneReading(g.PowerWatts)
	}
	return result
}

func cloneReading[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
