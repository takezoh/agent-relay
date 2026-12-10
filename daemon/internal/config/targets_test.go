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
		{"name": "sbx-custom", "orca": "orca", "hops": [{"kind": "sbx", "vm": "orca-2"}]}
	]}`)
	targets, err := ParseTargets(raw)
	if err != nil {
		t.Fatalf("ParseTargets: %v", err)
	}
	if len(targets) != 3 || len(targets[0].Hops) != 0 || targets[2].Hops[0].VM != "orca-2" {
		t.Fatalf("targets = %+v", targets)
	}
}

func TestParseTargetsRejectsBadDocuments(t *testing.T) {
	cases := map[string]string{
		"empty list":      `{"targets": []}`,
		"unknown key":     `{"targets": [{"name": "a", "hop": []}]}`,
		"duplicate":       `{"targets": [{"name": "a"}, {"name": "a"}]}`,
		"bad name":        `{"targets": [{"name": "has space"}]}`,
		"unknown kind":    `{"targets": [{"name": "a", "hops": [{"kind": "docker", "vm": "x"}]}]}`,
		"ssh kind":        `{"targets": [{"name": "a", "hops": [{"kind": "ssh", "vm": "x"}]}]}`,
		"ssh host key":    `{"targets": [{"name": "a", "hops": [{"kind": "sbx", "vm": "x", "host": "h"}]}]}`,
		"option as vm":    `{"targets": [{"name": "a", "hops": [{"kind": "sbx", "vm": "-oProxyCommand=evil"}]}]}`,
		"space in vm":     `{"targets": [{"name": "a", "hops": [{"kind": "sbx", "vm": "a b"}]}]}`,
		"no vm on sbx":    `{"targets": [{"name": "a", "hops": [{"kind": "sbx"}]}]}`,
		"relative relayd": `{"targets": [{"name": "a", "relayd": "relayd"}]}`,
		"space in relayd": `{"targets": [{"name": "a", "relayd": "/opt/my tools/relayd"}]}`,
		"quote in relayd": `{"targets": [{"name": "a", "relayd": "/opt/'relayd'"}]}`,
		"shell in relayd": `{"targets": [{"name": "a", "relayd": "/opt/relayd;id"}]}`,
	}
	for name, raw := range cases {
		if _, err := ParseTargets([]byte(raw)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestParseTargetsReadsTheVMsRelayd(t *testing.T) {
	targets, err := ParseTargets([]byte(`{"targets": [{"name": "sbx", "orca": "/home/agent/.orca/cli/bin/orca",
		"relayd": "/home/agent/.local/lib/agent-relay/relayd", "hops": [{"kind": "sbx", "vm": "orca"}]}]}`))
	if err != nil {
		t.Fatalf("ParseTargets: %v", err)
	}
	if got := targets[0].Relayd; got != "/home/agent/.local/lib/agent-relay/relayd" {
		t.Fatalf("relayd = %q", got)
	}
}

func TestParseTargetsErrorNamesTheProblem(t *testing.T) {
	_, err := ParseTargets([]byte(`{"targets": [{"name": "a", "hops": [{"kind": "sbx", "vm": "-x"}]}]}`))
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
	if len(targets) != 2 || targets[1].Hops[0].VM != "orca" || targets[1].Hops[0].Kind != "sbx" || targets[1].Relayd == "" {
		t.Fatalf("targets = %+v", targets)
	}
}
