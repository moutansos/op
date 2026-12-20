package stats

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moutansos/op/internal/domain"
)

func gpuFixture(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
}

func gpuLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestLinuxGPUs(t *testing.T) {
	s := linuxGPUs{sys: t.TempDir(), proc: t.TempDir(), share: t.TempDir()}
	calls := 0
	s.nvidia = func() []byte {
		calls++
		return []byte(`00000000:0A:00.0, NVIDIA Example, 0, 123, 4096, N/A, 23.45
driver warning
00000000:0B:00.0, NVIDIA Example, [Not Supported], N/A, 4096, 40, NaN
`)
	}
	if len(s.collect()) != 0 || calls != 0 {
		t.Fatal("queried absent GPU")
	}
	amd := s.sys + "/devices/0000:01:00.0"
	intel := s.sys + "/devices/0000:02:00.0"
	nv := s.sys + "/devices/0000:0a:00.0"
	drm := s.sys + "/class/drm/"
	gpuLink(t, amd, drm+"card0/device")
	gpuLink(t, amd, drm+"renderD128/device")
	gpuLink(t, intel, drm+"card1/device")
	gpuLink(t, nv, drm+"card2/device")
	gpuFixture(t, amd+"/vendor", "0x1002")
	gpuFixture(t, amd+"/device", "0x73ff")
	gpuFixture(t, amd+"/revision", "0xc7")
	gpuFixture(t, s.share+"/libdrm/amdgpu.ids", "73FF,\tC7,\tAMD Radeon RX 6600")
	gpuFixture(t, amd+"/gpu_busy_percent", "0")
	gpuFixture(t, amd+"/mem_info_vram_total", "8589934592")
	gpuFixture(t, amd+"/mem_info_vram_used", "0")
	gpuFixture(t, amd+"/hwmon/hwmon3/temp1_input", "42000")
	gpuFixture(t, amd+"/hwmon/hwmon3/power1_average", "12500000")
	gpuFixture(t, intel+"/vendor", "0x8086")
	gpuFixture(t, intel+"/device", "0xabcd")
	gpuFixture(t, s.share+"/misc/pci.ids", "8086  Intel\n\tabcd  Graphics")
	gpuFixture(t, intel+"/hwmon/hwmon4/temp1_input", "failed")
	gpuFixture(t, intel+"/hwmon/hwmon4/power1_input", "0")
	gpuFixture(t, intel+"/mem_info_gtt_total", "123")
	gpuFixture(t, nv+"/vendor", "0x10de")
	got := s.collect()
	if calls != 1 || len(got) != 4 {
		t.Fatalf("calls=%d devices=%+v", calls, got)
	}
	a, i, n, other := got[0], got[1], got[2], got[3]
	if a.Model != "AMD Radeon RX 6600" || a.CapturedAt.IsZero() || *a.UtilizationPercent != 0 || *a.DedicatedMemoryUsed != 0 || *a.DedicatedMemoryTotal != 8<<30 || *a.TemperatureC != 42 || *a.PowerWatts != 12.5 {
		t.Fatalf("AMD: %+v", a)
	}
	if i.Model != "Graphics" || i.TemperatureC != nil || *i.PowerWatts != 0 || i.DedicatedMemoryTotal != nil || i.UtilizationPercent != nil {
		t.Fatalf("Intel: %+v", i)
	}
	if n.Model != other.Model || n.DeviceID != "0000:0a:00.0" || other.DeviceID != "0000:0b:00.0" || *n.DedicatedMemoryUsed != 123<<20 || *n.PowerWatts != 23.45 || other.PowerWatts != nil || other.UtilizationPercent != nil {
		t.Fatalf("NVIDIA: %+v", got)
	}
	b, err := json.Marshal(domain.HostStats{GPUs: got})
	if err != nil || !strings.Contains(string(b), `"dedicatedMemoryUsed":0`) || strings.Count(string(b), `"utilizationPercent":0`) != 2 {
		t.Fatalf("wire format: %s %v", b, err)
	}
	gpuFixture(t, amd+"/power/runtime_status", "suspended")
	gpuFixture(t, nv+"/power/runtime_status", "suspending")
	got = s.collect()
	if calls != 1 || len(got) != 3 || got[0].TemperatureC != nil || got[0].UtilizationPercent != nil || got[2].PowerWatts != nil {
		t.Fatalf("suspended: %+v", got)
	}
	if err := os.RemoveAll(drm); err != nil {
		t.Fatal(err)
	}
	if got := s.collect(); len(got) != 0 {
		t.Fatalf("retained removed devices: %+v", got)
	}
}

func TestIntelClientDeltas(t *testing.T) {
	proc := t.TempDir()
	nodes := map[string]string{"card0": "0000:00:02.0", "renderD129": "0000:03:00.0"}
	cards := map[string]*domain.GPUStats{nodes["card0"]: {}, nodes["renderD129"]: {}}
	for _, fd := range []string{"1", "2", "3"} {
		gpuLink(t, "/dev/dri/card0", proc+"/42/fd/"+fd)
	}
	gpuLink(t, "/dev/dri/renderD129", proc+"/42/fd/4")
	write := func(ns, cycles, total string) {
		for fd, client := range map[string]string{"1": "1", "2": "1", "3": "2"} {
			gpuFixture(t, proc+"/42/fdinfo/"+fd, "drm-driver: i915\ndrm-client-id: "+client+"\ndrm-engine-render: "+ns+" ns")
		}
		gpuFixture(t, proc+"/42/fdinfo/4", "drm-driver: xe\ndrm-client-id: 1\ndrm-cycles-vcs: "+cycles+"\ndrm-total-cycles-vcs: "+total+"\ndrm-engine-capacity-vcs: 2")
	}
	var counters intelCounters
	now := time.Now()
	write("0", "10", "100")
	counters.sample(proc, now, nodes, cards)
	for _, g := range cards {
		if g.UtilizationPercent != nil {
			t.Fatal("invented first sample")
		}
	}
	write("100000000", "60", "200")
	counters.sample(proc, now.Add(time.Second), nodes, cards)
	if *cards[nodes["card0"]].UtilizationPercent != 20 || *cards[nodes["renderD129"]].UtilizationPercent != 25 {
		t.Fatal("incorrect engine deltas")
	}
	for _, g := range cards {
		g.UtilizationPercent = nil
	}
	write("0", "30", "300")
	counters.sample(proc, now.Add(2*time.Second), nodes, cards)
	write("100000000", "60", "400")
	counters.sample(proc, now.Add(3*time.Second), nodes, cards)
	for _, g := range cards {
		if g.UtilizationPercent == nil || *g.UtilizationPercent != 0 {
			t.Fatal("double-counted work after counter regression")
		}
	}
	// The card can suspend after DRM discovery but before fdinfo is read.
	device := t.TempDir() + "/" + nodes["renderD129"]
	gpuFixture(t, device+"/power/runtime_status", "suspended")
	nodes["renderD129"] = device
	counters.sample(proc, now.Add(4*time.Second), nodes, cards)
	for key := range counters.engines {
		if key.device == filepath.Base(device) {
			t.Fatal("sampled suspended Xe device")
		}
	}
	if counters.scanClients(proc, nodes, time.Now().Add(-time.Second)) {
		t.Fatal("ignored expired scan budget")
	}
}

func TestGPUProbeDoesNotBlockOrRetainStaleSamples(t *testing.T) {
	now := time.Now()
	c := newCollector(fakeHostMetrics{cpu: 10}, fakeProcessFactory{}, func() time.Time { return now }, 1)
	blocked := make(chan struct{})
	defer close(blocked)
	c.gpus.collect = func() []domain.GPUStats { <-blocked; return nil }
	c.gpus.last = []domain.GPUStats{{CapturedAt: now, PowerWatts: new(float64)}}
	first, err := c.Collect(context.Background(), domain.TmuxSnapshot{})
	if err != nil || first.Host.CPUPercent != 10 || len(first.Host.GPUs) != 1 {
		t.Fatalf("first: %+v %v", first, err)
	}
	*first.Host.GPUs[0].PowerWatts = 1
	if *c.gpus.latest(now)[0].PowerWatts != 0 {
		t.Fatal("caller mutated cached sample")
	}
	before := c.gpus.pending
	now = now.Add(time.Minute)
	second, err := c.Collect(context.Background(), domain.TmuxSnapshot{})
	if err != nil || second.Host.CPUPercent != 10 || second.Host.GPUs != nil || before != c.gpus.pending {
		t.Fatalf("second: %+v %v", second, err)
	}
}

func TestNVIDIAMissingAndTimeout(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if len(queryNVIDIA()) != 0 {
		t.Fatal("unexpected result without nvidia-smi")
	}
	path := dir + "/nvidia-smi"
	gpuFixture(t, path, "#!/bin/sh\nexec /bin/sleep 20")
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if len(queryNVIDIA()) != 0 || time.Since(start) > 5*time.Second {
		t.Fatal("nvidia-smi timeout")
	}
}

func TestIntegrationLinuxGPU(t *testing.T) {
	if os.Getenv("OP_GPU_INTEGRATION") != "1" {
		t.Skip("set OP_GPU_INTEGRATION=1 to inspect local GPUs")
	}
	data, err := json.Marshal(newGPUCollector()())
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(data))
}
