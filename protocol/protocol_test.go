package protocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// Every fixture must match the schema its name points at:
// `<device|router>-<frame>[-<variant>].json` -> `schema/<frame>.json`.
func TestFixturesMatchTheirSchemas(t *testing.T) {
	entries, err := os.ReadDir("fixtures")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no fixtures")
	}
	for _, entry := range entries {
		name := entry.Name()
		rest, ok := strings.CutPrefix(name, "device-")
		if !ok {
			rest, ok = strings.CutPrefix(name, "router-")
		}
		if !ok {
			t.Errorf("fixture %s must start with device- or router-", name)
			continue
		}
		frame, _, _ := strings.Cut(strings.TrimSuffix(rest, ".json"), "-")
		schemaRaw, err := os.ReadFile(filepath.Join("schema", frame+".json"))
		if err != nil {
			t.Errorf("fixture %s: no schema for %q: %v", name, frame, err)
			continue
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(schemaRaw, &schema); err != nil {
			t.Fatalf("schema %s: %v", frame, err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatalf("resolve %s: %v", frame, err)
		}
		raw, err := os.ReadFile(filepath.Join("fixtures", name))
		if err != nil {
			t.Fatal(err)
		}
		var instance any
		if err := json.Unmarshal(raw, &instance); err != nil {
			t.Fatalf("fixture %s: %v", name, err)
		}
		if err := resolved.Validate(instance); err != nil {
			t.Errorf("fixture %s does not match schema/%s.json: %v", name, frame, err)
		}
	}
}

func TestVersionIsTwo(t *testing.T) {
	if got := Version(); got != 2 {
		t.Fatalf("Version() = %d, want 2", got)
	}
}

// The tool names are the agent_call ops: the schema's enum must list exactly
// the tools, in the same order.
func TestToolsMatchTheAgentCallOps(t *testing.T) {
	raw, err := os.ReadFile("schema/agent_call.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct {
			Op struct {
				Enum []string `json:"enum"`
			} `json:"op"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	if names := ToolNames(); !slices.Equal(names, schema.Properties.Op.Enum) {
		t.Fatalf("tools.json names %v != agent_call op enum %v", names, schema.Properties.Op.Enum)
	}
	tools, err := Tools()
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		if tool.Title == "" || tool.Description == "" || len(tool.InputSchema) == 0 {
			t.Errorf("tool %q is incomplete", tool.Name)
		}
		var schema map[string]any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil || schema["type"] != "object" {
			t.Errorf("tool %q input schema must be an object schema: %v", tool.Name, err)
		}
	}
}
