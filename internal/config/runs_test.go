package config

import (
	"strings"
	"testing"
)

func TestRunsConfig(t *testing.T) {
	config, warnings, err := Migrate([]byte(`{"repoDirectory": "/src", "runs": {"enabled": true, "maxActive": 3, "directory": "/var/op-runs", "extra": 1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !config.Runs.Enabled || config.Runs.MaxActive != 3 || config.Runs.Directory != "/var/op-runs" {
		t.Errorf("runs: %+v", config.Runs)
	}
	if len(warnings) != 1 || warnings[0].Path != "runs.extra" {
		t.Errorf("unknown runs fields should warn: %+v", warnings)
	}
	if defaults, _, _ := Migrate([]byte(`{}`)); defaults.Runs.Enabled || defaults.Runs.MaxActive != 8 {
		t.Errorf("runs are off by default: %+v", defaults.Runs)
	}
	if err := validateRuns(RunsConfig{MaxActive: 8, Directory: "/var/op-runs"}); err != nil {
		t.Errorf("valid runs config: %v", err)
	}
	for _, runs := range []RunsConfig{{MaxActive: 0}, {MaxActive: 65}, {MaxActive: 1, Directory: "relative"}} {
		if err := validateRuns(runs); err == nil || !strings.Contains(err.Error(), "runs.") {
			t.Errorf("%+v should be refused: %v", runs, err)
		}
	}
}
