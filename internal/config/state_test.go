package config

import (
	"strings"
	"testing"
	"time"
)

func TestStateConfigurationMigration(t *testing.T) {
	cfg, warnings, err := Migrate([]byte(`{"server":{"state":{"instanceId":"child-one","refreshInterval":"2s","heartbeatInterval":"10s","staleAfter":"1m"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings: %v", warnings)
	}
	s := cfg.Server.State
	if s.InstanceID != "child-one" || s.RefreshInterval.Duration != 2*time.Second || s.HeartbeatInterval.Duration != 10*time.Second || s.StaleAfter.Duration != time.Minute {
		t.Fatalf("lost state config: %+v", s)
	}
}

func TestParentConfiguration(t *testing.T) {
	cfg, warnings, err := Migrate([]byte(`{"server":{"parent":{"url":"https://muxplane.example"}}}`))
	if err != nil || len(warnings) != 0 {
		t.Fatalf("%v, warnings %v", err, warnings)
	}
	if cfg.Server.Parent.URL != "https://muxplane.example" || cfg.Server.Parent.CredentialFile != "~/.config/op/parent-credential" {
		t.Fatalf("parent = %+v", cfg.Server.Parent)
	}
	cfg.Server.TokenFile, cfg.Server.Parent.CredentialFile = "", "/credential"
	if err := validateServer(cfg.Server); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"file:///tmp/parent", "https://user:pass@parent", "http://8.8.8.8", "https://parent#x"} {
		cfg.Server.Parent.URL = url
		if err := validateServer(cfg.Server); err == nil {
			t.Errorf("accepted %q", url)
		}
	}
}

func TestRetiredParentProtocolWarns(t *testing.T) {
	_, warnings, err := Migrate([]byte(`{"server":{"state":{"parentUrl":"https://parent/v1/op/state","parentEventsUrl":"","parentToken":"secret"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 2 {
		t.Fatalf("warnings = %+v", warnings)
	}
	for _, warning := range warnings {
		if warning.Code != WarningDeprecatedField || strings.Contains(warning.Message, "secret") {
			t.Fatalf("warning = %+v", warning)
		}
	}
}

func TestInlineServerTokenMigration(t *testing.T) {
	cfg, warnings, err := Migrate([]byte(`{"server":{"enabled":true,"token":"configured-api-token"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 || !cfg.Server.Enabled || cfg.Server.Token != "configured-api-token" {
		t.Fatalf("inline server credentials lost: %+v, warnings=%v", cfg.Server, warnings)
	}
}
