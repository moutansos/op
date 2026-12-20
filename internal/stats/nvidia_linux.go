package stats

import (
	"bytes"
	"context"
	"encoding/csv"
	"os/exec"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

func queryNVIDIA() []byte {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=pci.bus_id,name,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw",
		"--format=csv,noheader,nounits")
	cmd.WaitDelay = 100 * time.Millisecond
	data, _ := cmd.Output() // Other devices may have reported successfully.
	return data
}

func mergeNVIDIA(cards map[string]*domain.GPUStats, data []byte, now time.Time) {
	for line := range bytes.Lines(data) {
		reader := csv.NewReader(bytes.NewReader(line))
		reader.TrimLeadingSpace = true
		reader.FieldsPerRecord = 7
		row, err := reader.Read()
		if err != nil {
			continue
		}
		for i := range row {
			row[i] = strings.TrimSpace(row[i])
		}
		id := pciAddress(row[0])
		if id == "" {
			continue
		}
		g := cards[id]
		if g == nil {
			g = &domain.GPUStats{DeviceID: id, Vendor: "NVIDIA", CapturedAt: now}
			cards[id] = g
		}
		if row[1] != "" && row[1] != "N/A" && !strings.HasPrefix(row[1], "[") {
			g.Model = row[1]
		}
		g.UtilizationPercent = gpuNumber(row[2], 1, 0, 100)
		g.DedicatedMemoryUsed = gpuBytes(row[3], 1<<20)
		g.DedicatedMemoryTotal = gpuBytes(row[4], 1<<20)
		g.TemperatureC = gpuNumber(row[5], 1, -273.15, 250)
		g.PowerWatts = gpuNumber(row[6], 1, 0, 1e5)
	}
}
