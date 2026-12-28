package stats

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/moutansos/op/internal/domain"
)

func TestWindowsGPUCountersByAdapterAndEngine(t *testing.T) {
	const sample = `{"Adapters":[
		{"Luid":"0x00000000_0x000000ab","Model":"Twin","Vendor":4318,"Dedicated":8589934592,"Shared":4294967296},
		{"Luid":"0x00000001_0x000000ab","Model":"Twin","Vendor":4318},
		{"Luid":"0x00000000_0x000000cd","Model":"Integrated","Vendor":32902},
		{"Luid":"0x00000000_0x000000ef","Model":"Linked","Vendor":4098,"Dedicated":2000}],
		"Memory":[
		{"Name":"luid_0x00000001_0x000000ab_phys_0","Dedicated":42},
		{"Name":"luid_0x00000000_0x000000AB_phys_0","Dedicated":0,"Shared":321},
		{"Name":"luid_0x00000000_0x000000ef_phys_0","Shared":11},
		{"Name":"luid_0x00000000_0x000000ef_phys_1","Shared":12},
		{"Name":"luid_0x00000000_0xdeadbeef_phys_0","Dedicated":999}],
		"Engines":[
		{"Name":"pid_5_luid_0x00000000_0x000000ab_phys_0_eng_0_engtype_3D","Running":20,"Timestamp":200},
		{"Name":"pid_6_luid_0x00000000_0x000000ab_phys_0_eng_0_engtype_3D","Running":30,"Timestamp":200},
		{"Name":"pid_5_luid_0x00000000_0x000000ab_phys_0_eng_1_engtype_Copy","Running":40,"Timestamp":200},
		{"Name":"pid_5_luid_0x00000001_0x000000ab_phys_0_eng_0_engtype_3D","Running":0,"Timestamp":200},
		{"Name":"pid_7_luid_0x00000000_0x000000ef_phys_1_eng_0_engtype_3D","Running":80,"Timestamp":200}]}`
	var first windowsGPUSample
	if err := json.Unmarshal([]byte(sample), &first); err != nil {
		t.Fatal(err)
	}
	for i, running := range []uint64{10, 0, 10, 0, 0} {
		first.Engines[i].Timestamp = 100
		first.Engines[i].Running = &running
	}
	baseline, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	proc := newFakeWindowsProcess()
	proc.lines <- string(baseline)
	proc.lines <- sample
	proc.lines <- sample
	proc.lines <- `{"Adapters":[]}`
	p := windowsGPUProbe{start: func() (windowsHostProcess, error) { return proc, nil }, timeout: time.Second}
	gpus := p.collect()
	if len(gpus) != 5 || gpus[0].UtilizationPercent != nil || gpus[0].CapturedAt.IsZero() {
		t.Fatalf("warmup: %+v", gpus)
	}
	gpus = p.collect()
	a, b, c, d, e := gpus[0], gpus[1], gpus[2], gpus[3], gpus[4]
	if a.Vendor != "NVIDIA" || a.Model != b.Model || a.DeviceID == b.DeviceID || *a.UtilizationPercent != 40 || *b.UtilizationPercent != 0 {
		t.Fatalf("twins: %+v %+v", a, b)
	}
	if *a.DedicatedMemoryTotal != 8<<30 || *a.SharedMemoryTotal != 4<<30 || *a.DedicatedMemoryUsed != 0 || *a.SharedMemoryUsed != 321 || *b.DedicatedMemoryUsed != 42 || b.SharedMemoryUsed != nil {
		t.Fatalf("memory: %+v %+v", a, b)
	}
	if c.Vendor != "Intel" || c.DedicatedMemoryUsed != nil || c.UtilizationPercent != nil || c.PowerWatts != nil || c.TemperatureC != nil {
		t.Fatalf("missing counters: %+v", c)
	}
	if d.Vendor != "AMD" || d.DeviceID == e.DeviceID || *d.SharedMemoryUsed != 11 || *e.SharedMemoryUsed != 12 || d.DedicatedMemoryTotal != nil || d.UtilizationPercent != nil || *e.UtilizationPercent != 80 {
		t.Fatalf("linked adapters: %+v %+v", d, e)
	}
	if p.collect()[0].UtilizationPercent != nil || len(p.collect()) != 0 {
		t.Fatal("reused a zero-length interval or retained removed adapters")
	}
}

func TestWindowsGPULinkedCardsSurvivePartialCounters(t *testing.T) {
	const adapters = `{"Adapters":[{"Luid":"0x00000000_0x000000ef","Dedicated":2000}]}`
	proc := newFakeWindowsProcess(
		`{"Adapters":[{"Luid":"0x00000000_0x000000ef","Dedicated":2000}],"Memory":[{"Name":"luid_0x00000000_0x000000ef_phys_0","Shared":11},{"Name":"luid_0x00000000_0x000000ef_phys_1","Shared":12}]}`,
		`{"Engines":[{"Name":"pid_1_luid_0x00000000_0x000000ef_phys_1_eng_0_engtype_3D","Running":0,"Timestamp":100}]}`+"\n"+
			`{"Engines":[{"Name":"pid_2_luid_0x00000000_0x000000ef_phys_1_eng_0_engtype_3D","Running":0,"Timestamp":100}]}`+"\n"+adapters,
		adapters, `{"Adapters":[]}`, adapters,
	)
	p := windowsGPUProbe{start: func() (windowsHostProcess, error) { return proc, nil }, timeout: time.Second}
	initial := p.collect()
	for i := range 2 {
		cards := p.collect()
		if len(cards) != 2 || cards[0].DeviceID != initial[0].DeviceID || cards[1].DeviceID != initial[1].DeviceID {
			t.Fatalf("changed linked identities: %+v", cards)
		}
		for _, g := range cards {
			if g.SharedMemoryUsed != nil || g.DedicatedMemoryTotal != nil || g.SharedMemoryTotal != nil {
				t.Fatalf("stale usage or duplicated capacity: %+v", g)
			}
		}
		if i == 0 && len(p.previous) != 2 {
			t.Fatalf("lost engine batch: %+v", p.previous)
		}
	}
	if len(p.collect()) != 0 || len(p.collect()) != 1 {
		t.Fatal("retained linked indices after DXGI removal")
	}
}

func TestWindowsGPUProbeFailures(t *testing.T) {
	for _, mode := range []string{"disabled", "timeout", "malformed", "exited"} {
		t.Run(mode, func(t *testing.T) {
			proc := newFakeWindowsProcess()
			starts := 0
			p := windowsGPUProbe{timeout: 10 * time.Millisecond, start: func() (windowsHostProcess, error) {
				starts++
				switch mode {
				case "disabled":
					return nil, errors.New("interop disabled")
				case "malformed":
					proc.lines <- "bad data"
				case "exited":
					proc.exit(nil)
				}
				return proc, nil
			}}
			if p.collect() != nil || p.collect() != nil || starts != 1 || (mode != "disabled" && !proc.closed) {
				t.Fatalf("failure did not stop worker and back off: %+v", p)
			}
		})
	}
}

func TestWindowsGPUProbeDoesNotDelayHost(t *testing.T) {
	c := newCollector(fakeHostMetrics{}, fakeProcessFactory{}, time.Now, 20)
	c.windows = fakeWindowsSource{sample: windowsHostSample{Stats: domain.WindowsHostStats{Ready: true, MemoryTotal: 123}}}
	blocked := make(chan struct{})
	defer close(blocked)
	c.windowsGPUs.collect = func() []domain.GPUStats { <-blocked; return nil }
	c.windowsGPUs.last = []domain.GPUStats{{CapturedAt: time.Now(), SharedMemoryUsed: new(uint64)}}
	s, err := c.Collect(context.Background(), domain.TmuxSnapshot{})
	if err != nil || !s.WindowsHost.Ready || s.WindowsHost.MemoryTotal != 123 || len(s.WindowsHost.GPUs) != 1 || len(s.Host.GPUs) != 0 {
		t.Fatalf("independent host stats: %+v, %v", s, err)
	}
	*s.WindowsHost.GPUs[0].SharedMemoryUsed = 42
	if *c.windowsGPUs.last[0].SharedMemoryUsed != 0 {
		t.Fatal("published a mutable reference to the last sample")
	}
}
