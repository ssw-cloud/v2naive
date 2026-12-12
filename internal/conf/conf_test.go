package conf

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadFromPathSpeedLimitInheritanceAndOverrides(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	content := `
SpeedLimit: 100
Nodes:
  - ApiHost: "https://panel.example"
    NodeID: 1
    ApiKey: "key-1"
  - ApiHost: "https://panel.example"
    NodeID: 2
    ApiKey: "key-2"
    SpeedLimit: 50
  - ApiHost: "https://panel.example"
    NodeID: 3
    ApiKey: "key-3"
    SpeedLimit: 0
  - ApiHost: "https://panel.example"
    NodeID: 4
    ApiKey: "key-4"
    SpeedLimit: 200
  - ApiHost: "https://panel.example"
    NodeID: 5
    ApiKey: "key-5"
    SpeedLimit: -10
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config failed: %v", err)
	}

	cfg := New()
	if err := cfg.LoadFromPath(path); err != nil {
		t.Fatalf("LoadFromPath failed: %v", err)
	}

	if cfg.SpeedLimit != 100 {
		t.Fatalf("expected global SpeedLimit=100, got %d", cfg.SpeedLimit)
	}
	want := []int{100, 50, 0, 200, 0}
	if len(cfg.NodeConfigs) != len(want) {
		t.Fatalf("expected %d nodes, got %d", len(want), len(cfg.NodeConfigs))
	}
	for i, expected := range want {
		if got := cfg.NodeConfigs[i].EffectiveSpeedLimit(); got != expected {
			t.Fatalf("node %d: expected EffectiveSpeedLimit=%d, got %d", cfg.NodeConfigs[i].NodeID, expected, got)
		}
	}
}

func TestLoadFromPathClampsNegativeGlobalSpeedLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	content := `
SpeedLimit: -25
Nodes:
  - ApiHost: "https://panel.example"
    NodeID: 1
    ApiKey: "key-1"
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config failed: %v", err)
	}

	cfg := New()
	if err := cfg.LoadFromPath(path); err != nil {
		t.Fatalf("LoadFromPath failed: %v", err)
	}
	if cfg.SpeedLimit != 0 {
		t.Fatalf("expected clamped global SpeedLimit=0, got %d", cfg.SpeedLimit)
	}
	if got := cfg.NodeConfigs[0].EffectiveSpeedLimit(); got != 0 {
		t.Fatalf("expected node EffectiveSpeedLimit=0, got %d", got)
	}
}
