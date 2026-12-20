package stats

import (
	"bufio"
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

type linuxGPUs struct {
	sys, proc, share string
	nvidia           func() []byte
	models           map[string]string
	intel            intelCounters
}

func newGPUCollector() func() []domain.GPUStats {
	s := &linuxGPUs{sys: "/sys", proc: "/proc", share: "/usr/share", nvidia: queryNVIDIA}
	return s.collect
}

var pciSlot = regexp.MustCompile(`^(?:0000)?([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7])$`)
var drmNode = regexp.MustCompile(`^(card|renderD)[0-9]+$`)

func pciAddress(name string) string {
	if m := pciSlot.FindStringSubmatch(strings.ToLower(name)); m != nil {
		return m[1]
	}
	return ""
}

func gpuFile(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return strings.TrimSpace(string(b))
}

func (s *linuxGPUs) collect() []domain.GPUStats {
	now := time.Now()
	cards := make(map[string]*domain.GPUStats)
	intelNodes := make(map[string]string)
	var nvidiaDirs []string
	add := func(path, node string) {
		dir, err := filepath.EvalSymlinks(path)
		if err != nil {
			return
		}
		id := pciAddress(filepath.Base(dir))
		if id == "" {
			return
		}
		if g := cards[id]; g != nil {
			if g.Vendor == "Intel" && g.UtilizationPercent == nil && !gpuSuspended(dir) {
				intelNodes[node] = dir
			}
			return
		}
		vendor := strings.TrimPrefix(gpuFile(dir, "vendor"), "0x")
		device := strings.TrimPrefix(gpuFile(dir, "device"), "0x")
		name := map[string]string{"1002": "AMD", "8086": "Intel", "10de": "NVIDIA"}[vendor]
		g := &domain.GPUStats{DeviceID: id, Vendor: cmp.Or(name, vendor, "GPU"), CapturedAt: now}
		cards[id] = g
		g.Model = s.model(dir, vendor, device)
		if name == "NVIDIA" {
			nvidiaDirs = append(nvidiaDirs, dir)
			return
		}
		if gpuSuspended(dir) {
			return
		}
		readSensors(dir, g)
		if name == "AMD" {
			// GTT is system RAM. Only the driver's VRAM pool belongs here.
			g.DedicatedMemoryUsed = gpuBytes(gpuFile(dir, "mem_info_vram_used"), 1)
			g.DedicatedMemoryTotal = gpuBytes(gpuFile(dir, "mem_info_vram_total"), 1)
		}
		if name == "Intel" && g.UtilizationPercent == nil {
			intelNodes[node] = dir
		}
	}
	drm := filepath.Join(s.sys, "class/drm")
	nodes, _ := os.ReadDir(drm)
	for _, n := range nodes {
		if drmNode.MatchString(n.Name()) {
			add(filepath.Join(drm, n.Name(), "device"), n.Name())
		}
	}
	// Compute-only boards may have no DRM node. Check runtime PM on these
	// too: initializing NVML can wake every NVIDIA device, even with -i.
	driver := filepath.Join(s.sys, "bus/pci/drivers/nvidia")
	entries, _ := os.ReadDir(driver)
	for _, entry := range entries {
		if pciAddress(entry.Name()) != "" {
			add(filepath.Join(driver, entry.Name()), "")
		}
	}
	s.intel.sample(s.proc, now, intelNodes, cards)
	if len(nvidiaDirs) > 0 && !slices.ContainsFunc(nvidiaDirs, gpuSuspended) {
		mergeNVIDIA(cards, s.nvidia(), now)
	}
	var result []domain.GPUStats
	for _, id := range slices.Sorted(maps.Keys(cards)) {
		result = append(result, *cards[id])
	}
	return result
}

func gpuSuspended(dir string) bool {
	switch gpuFile(dir, "power/runtime_status") {
	case "active", "unsupported":
		return false
	case "":
		_, err := os.Stat(filepath.Join(dir, "power/runtime_status"))
		return !os.IsNotExist(err)
	default:
		return true
	}
}

func gpuBytes(raw string, unit uint64) *uint64 {
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n > ^uint64(0)/unit {
		return nil
	}
	n *= unit
	return &n
}

func gpuNumber(raw string, scale, minValue, maxValue float64) *float64 {
	v, err := strconv.ParseFloat(raw, 64)
	v /= scale
	if err != nil || !finite(v) || v < minValue || v > maxValue {
		return nil
	}
	return &v
}

func readSensors(dir string, g *domain.GPUStats) {
	g.UtilizationPercent = gpuNumber(gpuFile(dir, "gpu_busy_percent"), 1, 0, 100)
	monitors, _ := filepath.Glob(filepath.Join(dir, "hwmon/hwmon*"))
	for _, hw := range monitors {
		if g.TemperatureC == nil {
			g.TemperatureC = gpuNumber(gpuFile(hw, "temp1_input"), 1000, -273.15, 250)
		}
		for _, file := range []string{"power1_average", "power1_input"} {
			if g.PowerWatts == nil {
				g.PowerWatts = gpuNumber(gpuFile(hw, file), 1e6, 0, 1e5)
			}
		}
	}
}

// Resolve the model once per PCI ID/revision. libdrm can distinguish AMD
// products that share a device ID in pci.ids. Neither database is required.
func (s *linuxGPUs) model(dir, vendor, device string) string {
	rev := strings.TrimPrefix(gpuFile(dir, "revision"), "0x")
	key := vendor + ":" + device + ":" + rev
	if model, ok := s.models[key]; ok {
		return model
	}
	if s.models == nil {
		s.models = make(map[string]string)
	}
	var model string
	if vendor == "1002" {
		model = lookupModel(filepath.Join(s.share, "libdrm/amdgpu.ids"), vendor, device, rev, true)
	}
	for _, file := range []string{"hwdata/pci.ids", "misc/pci.ids"} {
		if model == "" {
			model = lookupModel(filepath.Join(s.share, file), vendor, device, rev, false)
		}
	}
	s.models[key] = cmp.Or(model, device)
	return s.models[key]
}

func lookupModel(path, vendor, device, rev string, amd bool) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	inVendor := false
	for lines := bufio.NewScanner(f); lines.Scan(); {
		line := lines.Text()
		if amd {
			parts := strings.SplitN(line, ",", 3)
			if len(parts) == 3 && strings.EqualFold(strings.TrimSpace(parts[0]), device) && strings.EqualFold(strings.TrimSpace(parts[1]), rev) {
				return strings.TrimSpace(parts[2])
			}
		} else if line != "" && line[0] != '#' && line[0] != '\t' {
			if inVendor {
				break
			}
			inVendor = strings.HasPrefix(line, vendor+" ")
		} else if inVendor && strings.HasPrefix(line, "\t"+device+" ") {
			return strings.TrimSpace(line[1+len(device):])
		}
	}
	return ""
}
