package stats

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

// DRM fdinfo exposes per-client engine time (i915) or busy/total cycles
// (Xe). Only visible clients can contribute. Deduplicate shared file
// descriptors by PCI address and client ID, including across processes.
type intelCounters struct {
	at      time.Time
	engines map[intelEngine]engineCounter
}

type intelEngine struct{ device, client, class string }
type engineCounter struct{ busy, total, capacity uint64 }

func (prev *intelCounters) sample(proc string, now time.Time, nodes map[string]string, cards map[string]*domain.GPUStats) {
	next := intelCounters{at: now, engines: make(map[intelEngine]engineCounter)}
	if len(nodes) != 0 {
		processes, _ := os.ReadDir(proc)
		for _, pid := range processes {
			if _, err := strconv.Atoi(pid.Name()); err != nil {
				continue
			}
			dir := filepath.Join(proc, pid.Name())
			fds, _ := os.ReadDir(filepath.Join(dir, "fd"))
			for _, fd := range fds {
				target, err := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
				if err != nil || !strings.HasPrefix(target, "/dev/dri/") {
					continue
				}
				id := nodes[filepath.Base(target)]
				if id != "" && cards[id].UtilizationPercent == nil {
					next.readClient(id, gpuFile(dir, "fdinfo/"+fd.Name()))
				}
			}
		}
	}
	// Sum client shares of each engine class and report the busiest class.
	type engineClass struct{ device, class string }
	usage := map[engineClass]float64{}
	for key, c := range next.engines {
		old, ok := prev.engines[key]
		if !ok || c.busy < old.busy || c.capacity != old.capacity {
			continue
		}
		var elapsed uint64
		if c.total == 0 && old.total == 0 && now.After(prev.at) {
			elapsed = uint64(now.Sub(prev.at))
		} else if c.total > old.total && old.total != 0 {
			elapsed = c.total - old.total
		} else {
			continue
		}
		usage[engineClass{key.device, key.class}] += 100 * float64(c.busy-old.busy) / float64(elapsed) / float64(c.capacity)
	}
	for key, percent := range usage {
		g := cards[key.device]
		if g.UtilizationPercent == nil || percent > *g.UtilizationPercent {
			v := min(100, percent)
			g.UtilizationPercent = &v
		}
	}
	*prev = next
}

func (s *intelCounters) readClient(id, info string) {
	var client, driver string
	values := make(map[string]uint64)
	for line := range strings.Lines(info) {
		key, raw, ok := strings.Cut(line, ":")
		if !ok || !strings.HasPrefix(key, "drm-") {
			continue
		}
		raw = strings.TrimSpace(raw)
		switch key {
		case "drm-client-id":
			client = raw
		case "drm-driver":
			driver = raw
		case "drm-pdev":
			if pciAddress(raw) != id {
				return
			}
		default:
			if value, err := strconv.ParseUint(strings.TrimSuffix(raw, " ns"), 10, 64); err == nil {
				values[key] = value
			}
		}
	}
	if client == "" || (driver != "i915" && driver != "xe") {
		return
	}
	for key, value := range values {
		var class string
		var total uint64
		switch {
		case strings.HasPrefix(key, "drm-engine-") && !strings.HasPrefix(key, "drm-engine-capacity-"):
			class = strings.TrimPrefix(key, "drm-engine-")
		case strings.HasPrefix(key, "drm-cycles-"):
			class = strings.TrimPrefix(key, "drm-cycles-")
			total = values["drm-total-cycles-"+class]
			if total == 0 {
				continue
			}
		default:
			continue
		}
		capacity := max(1, values["drm-engine-capacity-"+class])
		s.engines[intelEngine{id, client, class}] = engineCounter{value, total, capacity}
	}
}
