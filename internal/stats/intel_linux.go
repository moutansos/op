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
	if len(nodes) == 0 || !next.scanClients(proc, nodes, time.Now().Add(100*time.Millisecond)) {
		*prev = intelCounters{}
		return
	}
	// Sum client shares of each engine class and report the busiest class.
	type engineClass struct{ device, class string }
	usage := map[engineClass]float64{}
	for key, c := range next.engines {
		old, ok := prev.engines[key]
		if !ok || c.capacity != old.capacity {
			continue
		}
		// DRM counters may temporarily regress. Keep the high-water mark
		// so that recovery does not count the same work a second time.
		if c.busy < old.busy {
			c.busy = old.busy
			next.engines[key] = c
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

// Walk in batches so a process with many descriptors cannot monopolize the
// sampler. Discard incomplete scans instead of reporting a misleading zero.
func (s *intelCounters) scanClients(proc string, nodes map[string]string, deadline time.Time) bool {
	return scanNames(proc, deadline, func(pid string) bool {
		if _, err := strconv.Atoi(pid); err != nil {
			return true
		}
		dir := filepath.Join(proc, pid)
		return scanNames(filepath.Join(dir, "fd"), deadline, func(fd string) bool {
			target, err := os.Readlink(filepath.Join(dir, "fd", fd))
			if err == nil && strings.HasPrefix(target, "/dev/dri/") {
				device := nodes[filepath.Base(target)]
				// Xe can resume the GPU while generating fdinfo.
				if device != "" && !gpuSuspended(device) {
					s.readClient(filepath.Base(device), gpuFile(dir, "fdinfo/"+fd))
				}
			}
			return true
		})
	})
}

func scanNames(dir string, deadline time.Time, visit func(string) bool) bool {
	f, err := os.Open(dir)
	if err != nil {
		return true // A process may be inaccessible or have exited.
	}
	defer f.Close()
	for time.Now().Before(deadline) {
		names, err := f.Readdirnames(128)
		for _, name := range names {
			if !visit(name) {
				return false
			}
		}
		if err != nil {
			return true
		}
	}
	return false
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
