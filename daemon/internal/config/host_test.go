package config

import (
	"strings"
	"testing"
)

// hostEnv is a complete environment for Load: a Service Token and a state dir.
func hostEnv(extra map[string]string) func(string) string {
	base := map[string]string{EnvClientID: "id.access", EnvClientSecret: "secret", EnvStateDir: testStateDir}
	for k, v := range extra {
		base[k] = v
	}
	return func(name string) string { return base[name] }
}

const testStateDir = "/tmp/relay-state-test"

func TestHostNameComesFromTheEnvironmentLowerCased(t *testing.T) {
	cfg, err := Load(Flags{URL: "wss://relay.example.com"}, hostEnv(map[string]string{EnvHostName: " DESKTOP-EXAMPLE "}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HostName != "desktop-example" {
		t.Fatalf("HostName = %q", cfg.HostName)
	}
}

func TestHostNameFlagBeatsTheEnvironment(t *testing.T) {
	cfg, err := Load(Flags{URL: "wss://relay.example.com", HostName: "Linux-Host"},
		hostEnv(map[string]string{EnvHostName: "other"}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HostName != "linux-host" {
		t.Fatalf("HostName = %q", cfg.HostName)
	}
}

// A name the Worker would refuse is a configuration error, and the message names
// the variable to set (a bad OS name must not silently become a shared id).
func TestHostNameThatTheWorkerWouldRefuseIsAConfigurationError(t *testing.T) {
	for _, bad := range []string{"a:b", "has space", "-lead", strings.Repeat("x", 64)} {
		_, err := Load(Flags{URL: "wss://relay.example.com", HostName: bad}, hostEnv(nil))
		if err == nil || !strings.Contains(err.Error(), EnvHostName) {
			t.Fatalf("host %q: want an error naming %s, got %v", bad, EnvHostName, err)
		}
	}
}

func TestHostNameDefaultsToTheOperatingSystemName(t *testing.T) {
	cfg, err := Load(Flags{URL: "wss://relay.example.com"}, hostEnv(nil))
	if err != nil {
		t.Fatalf("Load: %v (set %s if the OS name is not a valid label)", err, EnvHostName)
	}
	if cfg.HostName == "" || cfg.HostName != strings.ToLower(cfg.HostName) {
		t.Fatalf("default HostName = %q", cfg.HostName)
	}
}
