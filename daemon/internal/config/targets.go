package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Target is one executor: a place where the Orca CLI runs. Hops are written
// outermost first; an empty list means this computer. Example:
//
//	{"targets": [
//	  {"name": "local"},
//	  {"name": "sbx", "hops": [{"kind": "sbx", "vm": "orca"}]},
//	  {"name": "linux-sbx", "orca": "orca", "hops": [
//	      {"kind": "ssh", "host": "dev@linux-host"},
//	      {"kind": "sbx", "vm": "orca"}]}
//	]}
type Target struct {
	// Name identifies the executor in logs and routes. Unique.
	Name string `json:"name"`
	// Orca is the CLI name or path as seen where the command ends (default
	// "orca"). For an empty hop list it defaults to the local ORCA_BIN instead.
	Orca string `json:"orca,omitempty"`
	// Hops is the chain of executors, outermost first.
	Hops []Hop `json:"hops,omitempty"`
}

// Hop is one step of a chain. Kind "ssh" sets Host; kind "sbx" sets VM.
type Hop struct {
	Kind string `json:"kind"`
	Host string `json:"host,omitempty"`
	VM   string `json:"vm,omitempty"`
}

// safeWord is a host or VM name that cannot be read as an option or contain
// whitespace or control characters.
var safeWord = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._@:-]*$`)

var targetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// LoadTargets reads and validates the targets file.
func LoadTargets(path string) ([]Target, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("targets file: %w", err)
	}
	targets, err := ParseTargets(raw)
	if err != nil {
		return nil, fmt.Errorf("targets file %s: %w", path, err)
	}
	return targets, nil
}

// ParseTargets validates the JSON document. Unknown fields are rejected, so a
// misspelt key cannot silently mean "local".
func ParseTargets(raw []byte) ([]Target, error) {
	var doc struct {
		Targets []Target `json:"targets"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if len(doc.Targets) == 0 {
		return nil, errors.New("no targets: list at least one executor (an empty hops list is this computer)")
	}
	seen := map[string]bool{}
	var problems []error
	for i, t := range doc.Targets {
		name := strings.TrimSpace(t.Name)
		if !targetName.MatchString(name) {
			problems = append(problems, fmt.Errorf("target #%d: name %q must be letters, digits, '.', '_' or '-'", i+1, t.Name))
			continue
		}
		if seen[name] {
			problems = append(problems, fmt.Errorf("target %q is defined twice", name))
		}
		seen[name] = true
		if strings.TrimSpace(t.Orca) != t.Orca {
			problems = append(problems, fmt.Errorf("target %q: orca has leading or trailing spaces", name))
		}
		for j, h := range t.Hops {
			if err := validateHop(h); err != nil {
				problems = append(problems, fmt.Errorf("target %q hop #%d: %w", name, j+1, err))
			}
		}
	}
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	return doc.Targets, nil
}

func validateHop(h Hop) error {
	switch h.Kind {
	case "ssh":
		if h.VM != "" {
			return errors.New("an ssh hop takes host, not vm")
		}
		if !safeWord.MatchString(h.Host) {
			return fmt.Errorf("ssh host %q must be a destination such as user@host (no leading '-', no spaces)", h.Host)
		}
	case "sbx":
		if h.Host != "" {
			return errors.New("an sbx hop takes vm, not host")
		}
		if !safeWord.MatchString(h.VM) {
			return fmt.Errorf("sbx vm %q must be a sandbox name (no leading '-', no spaces)", h.VM)
		}
	default:
		return fmt.Errorf("unknown hop kind %q (want \"ssh\" or \"sbx\")", h.Kind)
	}
	return nil
}
