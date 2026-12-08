package config

import (
	"os"
	"strings"
	"testing"
)

func TestParseTargetsAcceptsLocalSbxAndNestedChain(t *testing.T) {
	raw := []byte(`{"targets": [
		{"name": "local"},
		{"name": "sbx", "hops": [{"kind": "sbx", "vm": "orca"}]},
		{"name": "linux-sbx", "orca": "orca", "hops": [{"kind": "ssh", "host": "dev@linux-host"}, {"kind": "sbx", "vm": "orca"}]}
	]}`)
	targets, err := ParseTargets(raw)
	if err != nil {
		t.Fatalf("ParseTargets: %v", err)
	}
	if len(targets) != 3 || len(targets[0].Hops) != 0 || targets[2].Hops[0].Host != "dev@linux-host" {
		t.Fatalf("targets = %+v", targets)
	}
}

func TestParseTargetsRejectsBadDocuments(t *testing.T) {
	cases := map[string]string{
		"empty list":     `{"targets": []}`,
		"unknown key":    `{"targets": [{"name": "a", "hop": []}]}`,
		"duplicate":      `{"targets": [{"name": "a"}, {"name": "a"}]}`,
		"bad name":       `{"targets": [{"name": "has space"}]}`,
		"unknown kind":   `{"targets": [{"name": "a", "hops": [{"kind": "docker", "vm": "x"}]}]}`,
		"ssh with vm":    `{"targets": [{"name": "a", "hops": [{"kind": "ssh", "host": "h", "vm": "x"}]}]}`,
		"sbx with host":  `{"targets": [{"name": "a", "hops": [{"kind": "sbx", "vm": "x", "host": "h"}]}]}`,
		"option as host": `{"targets": [{"name": "a", "hops": [{"kind": "ssh", "host": "-oProxyCommand=evil"}]}]}`,
		"space in vm":    `{"targets": [{"name": "a", "hops": [{"kind": "sbx", "vm": "a b"}]}]}`,
		"no host on ssh": `{"targets": [{"name": "a", "hops": [{"kind": "ssh"}]}]}`,
	}
	for name, raw := range cases {
		if _, err := ParseTargets([]byte(raw)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestParseTargetsErrorNamesTheProblem(t *testing.T) {
	_, err := ParseTargets([]byte(`{"targets": [{"name": "a", "hops": [{"kind": "ssh", "host": "-x"}]}]}`))
	if err == nil || !strings.Contains(err.Error(), "leading '-'") {
		t.Fatalf("error should say why: %v", err)
	}
}

func TestLoadTargetsReadsTheFlagPathThroughConfig(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/targets.json"
	if err := os.WriteFile(path, []byte(`{"targets":[{"name":"local"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(Flags{URL: "wss://relay.example.com", TokenFile: "", OrcaTargets: path},
		env(map[string]string{EnvClientID: "id", EnvClientSecret: "secret", EnvStateDir: dir}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OrcaTargetsPath != path {
		t.Fatalf("OrcaTargetsPath = %q", cfg.OrcaTargetsPath)
	}
	targets, err := LoadTargets(cfg.OrcaTargetsPath)
	if err != nil || len(targets) != 1 {
		t.Fatalf("LoadTargets = %+v, %v", targets, err)
	}
}

// The example shipped under docs/operations must stay a valid targets file.
func TestShippedExampleTargetsFileIsValid(t *testing.T) {
	targets, err := LoadTargets("../../../docs/operations/orca-targets.example.json")
	if err != nil {
		t.Fatalf("example file: %v", err)
	}
	if len(targets) != 2 || targets[1].Hops[1].VM != "orca" {
		t.Fatalf("targets = %+v", targets)
	}
}
