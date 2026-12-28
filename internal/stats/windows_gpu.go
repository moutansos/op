package stats

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

//go:embed windows_gpu.ps1
var windowsGPUScript string

// gpuSampler serializes calls to collect on a background goroutine. Keep the
// GPU worker separate: a blocked driver or CIM provider must never hold up
// Windows CPU, memory or process samples.
type windowsGPUProbe struct {
	start     func() (windowsHostProcess, error)
	timeout   time.Duration
	process   windowsHostProcess
	nextStart time.Time
	previous  map[string]windowsEngine
	indices   map[string][]string
}

func (p *windowsGPUProbe) collect() []domain.GPUStats {
	if p.process == nil {
		if time.Now().Before(p.nextStart) {
			return nil
		}
		process, err := p.start()
		if err != nil {
			p.nextStart = time.Now().Add(windowsStatsRetryAfter)
			return nil
		}
		p.process = process
	}
	if p.process.Request() == nil {
		timer := time.NewTimer(p.timeout)
		defer timer.Stop()
		if sample, ok := readWindowsGPUSample(p.process.Lines(), timer.C); ok {
			return p.readings(sample, time.Now())
		}
	}
	p.process.Close()
	p.process, p.previous = nil, nil
	p.nextStart = time.Now().Add(windowsStatsRetryAfter)
	return nil
}

// One deadline covers all engine batches and the final adapter record.
func readWindowsGPUSample(lines <-chan string, timeout <-chan time.Time) (windowsGPUSample, bool) {
	var engines []windowsEngine
	for {
		select {
		case line, ok := <-lines:
			var part windowsGPUSample
			if !ok || json.Unmarshal([]byte(line), &part) != nil || len(engines)+len(part.Engines) > 32768 {
				return windowsGPUSample{}, false
			}
			engines = append(engines, part.Engines...)
			if part.Adapters != nil {
				part.Engines = engines
				return part, true
			}
		case <-timeout:
			return windowsGPUSample{}, false
		}
	}
}

type windowsGPUSample struct {
	Adapters []struct {
		LUID, Model       string
		Vendor            uint32
		Dedicated, Shared uint64
	}
	Memory []struct {
		Name              string
		Dedicated, Shared *uint64
	}
	Engines []windowsEngine
}

type windowsEngine struct {
	Name      string
	Running   *uint64
	Timestamp uint64
}

// A physical index is local to its LUID. Most multi-GPU machines have
// several different LUIDs, each with a phys_0.
const gpuInstance = `luid_(0x[0-9a-f]{8}_0x[0-9a-f]{8})_phys_([0-9]+)`

var memoryInstance = regexp.MustCompile(`^` + gpuInstance + `$`)
var engineInstance = regexp.MustCompile(`^pid_[0-9]+_` + gpuInstance + `_eng_([0-9]+)_engtype_.+$`)

func (p *windowsGPUProbe) readings(sample windowsGPUSample, now time.Time) []domain.GPUStats {
	byLUID := make(map[string]map[string]*domain.GPUStats)
	card := func(luid, index string) *domain.GPUStats {
		if byLUID[luid] == nil {
			byLUID[luid] = make(map[string]*domain.GPUStats)
		}
		if byLUID[luid][index] == nil {
			byLUID[luid][index] = &domain.GPUStats{DeviceID: luid + ":" + index, CapturedAt: now}
		}
		return byLUID[luid][index]
	}
	for _, m := range sample.Memory {
		if match := memoryInstance.FindStringSubmatch(strings.ToLower(m.Name)); match != nil {
			g := card(match[1], match[2])
			g.DedicatedMemoryUsed, g.SharedMemoryUsed = m.Dedicated, m.Shared
		}
	}

	// Both raw clocks use 100 ns ticks. Calculate each PID's contribution
	// only across consecutive samples, then take the busiest engine sum.
	current := make(map[string]windowsEngine, len(sample.Engines))
	busy := make(map[string]float64)
	for _, e := range sample.Engines {
		name := strings.ToLower(e.Name)
		match := engineInstance.FindStringSubmatch(name)
		if match == nil || e.Running == nil || e.Timestamp == 0 {
			continue
		}
		g := card(match[1], match[2])
		current[name] = e
		prev, ok := p.previous[name]
		if !ok || e.Timestamp <= prev.Timestamp || *e.Running < *prev.Running {
			continue
		}
		key := g.DeviceID + ":" + match[3]
		busy[key] += 100 * float64(*e.Running-*prev.Running) / float64(e.Timestamp-prev.Timestamp)
		if g.UtilizationPercent == nil || busy[key] > *g.UtilizationPercent {
			percent := min(100, busy[key])
			g.UtilizationPercent = &percent
		}
	}
	p.previous = current

	// DXGI is authoritative for hardware identity. Ignore orphan counters
	// and still show adapters whose counters are missing or warming up.
	var result []domain.GPUStats
	indices := make(map[string][]string, len(sample.Adapters))
	for _, a := range sample.Adapters {
		luid := strings.ToLower(a.LUID)
		// A linked adapter can temporarily lose some or all counter
		// instances. Retain its indices (never the readings) until DXGI
		// stops listing this LUID.
		for _, index := range p.indices[luid] {
			card(luid, index)
		}
		known := len(byLUID[luid]) != 0
		if !known {
			card(luid, "0")
		}
		cards := byLUID[luid]
		ordered := slices.Sorted(maps.Keys(cards))
		if known {
			indices[luid] = ordered
		}
		for _, index := range ordered {
			g := cards[index]
			g.Model = a.Model
			g.Vendor = map[uint32]string{0x1002: "AMD", 0x8086: "Intel", 0x10de: "NVIDIA"}[a.Vendor]
			if g.Vendor == "" {
				g.Vendor = fmt.Sprintf("%04x", a.Vendor)
			}
			// DXGI reports capacity for the whole logical adapter. Don't
			// duplicate it across linked physical devices.
			if len(cards) == 1 {
				g.DedicatedMemoryTotal, g.SharedMemoryTotal = &a.Dedicated, &a.Shared
			}
			result = append(result, *g)
		}
	}
	p.indices = indices
	return result
}
