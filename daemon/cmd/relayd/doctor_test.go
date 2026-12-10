package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// `doctor` used to hang forever when ORCA_BIN pointed at the Orca desktop app:
// Orca.exe starts a GUI and never returns. Every CLI check is now bounded, so
// these tests use a stand-in binary that answers like a GUI (never) and one that
// answers like the CLI.

func writeFakeOrca(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a #!/bin/sh stand-in")
	}
	path := filepath.Join(t.TempDir(), "orca")
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatalf("write stand-in: %v", err)
	}
	return path
}

// doctorEnv configures a runnable doctor (URL and a token pair) with `bin` as
// the Orca executable. The loopback port is 0 so the check never collides with
// a daemon that happens to be running.
func doctorEnv(t *testing.T, bin string) {
	t.Helper()
	t.Setenv("AGENT_RELAY_WS_URL", "wss://relay.example.com/device/ws")
	t.Setenv("AGENT_RELAY_CLIENT_ID", "test-client-id")
	t.Setenv("AGENT_RELAY_CLIENT_SECRET", "test-client-secret")
	t.Setenv("AGENT_RELAY_STATE_DIR", t.TempDir())
	t.Setenv("AGENT_RELAY_MCP_ADDR", "127.0.0.1:0")
	t.Setenv("ORCA_BIN", bin)
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	saved := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(r)
		done <- string(raw)
	}()
	runErr := fn()
	w.Close()
	os.Stdout = saved
	return <-done, runErr
}

func TestDoctorReturnsWhenTheBinaryNeverAnswers(t *testing.T) {
	bin := writeFakeOrca(t, "#!/bin/sh\n# a GUI: never prints, never exits\nsleep 30\n")
	doctorEnv(t, bin)

	started := time.Now()
	out, err := captureStdout(t, func() error { return doctorCommand(nil) })
	elapsed := time.Since(started)

	if err == nil {
		t.Fatalf("doctor must report the failure, got nil\n%s", out)
	}
	// The --version probe is 3s; the bot list is skipped, so the whole run is
	// far below the 30s budget.
	if elapsed > doctorBudget {
		t.Fatalf("doctor took %s, over its %s budget", elapsed, doctorBudget)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("the failed probe should be caught in a few seconds, took %s", elapsed)
	}
	if !strings.Contains(out, "did not answer --version") {
		t.Fatalf("doctor must say the probe timed out:\n%s", out)
	}
	if !strings.Contains(out, "desktop Orca.exe") {
		t.Fatalf("doctor must name the GUI/app mix-up:\n%s", out)
	}
	if !strings.Contains(out, "skipped") {
		t.Fatalf("bot list must be skipped once the CLI probe failed:\n%s", out)
	}
}

func TestDoctorAcceptsACLIThatAnswers(t *testing.T) {
	bin := writeFakeOrca(t, `#!/bin/sh
case "$1" in
  --version) echo "orca 1.2.3"; exit 0 ;;
esac
printf '%s' '{"ok":true,"result":{"bots":[{"id":"c915bfa1-c423-4deb-96f3-3552d45f0222","name":"Developer"}]}}'
`)
	doctorEnv(t, bin)

	started := time.Now()
	out, err := captureStdout(t, func() error { return doctorCommand(nil) })
	if err != nil {
		t.Fatalf("doctor failed on a working CLI: %v\n%s", err, out)
	}
	if elapsed := time.Since(started); elapsed > doctorBudget {
		t.Fatalf("doctor took %s", elapsed)
	}
	if !strings.Contains(out, "orca 1.2.3") {
		t.Fatalf("doctor must print the version:\n%s", out)
	}
	if !strings.Contains(out, "1 bots") {
		t.Fatalf("doctor must report the bot snapshot:\n%s", out)
	}
}

// A hang during `bot list` (the probe answered, the real call does not) is
// bounded by the per-call timeout and the group budget.
func TestDoctorBoundsASilentBotList(t *testing.T) {
	bin := writeFakeOrca(t, `#!/bin/sh
case "$1" in
  --version) echo "orca 1.2.3"; exit 0 ;;
esac
sleep 30
`)
	doctorEnv(t, bin)
	t.Setenv("AGENT_RELAY_ORCA_TIMEOUT", "") // unused: the flag is what matters; default 20s

	started := time.Now()
	out, err := captureStdout(t, func() error {
		return doctorCommand([]string{"--orca-timeout", "500ms"})
	})
	elapsed := time.Since(started)

	if err == nil {
		t.Fatalf("doctor must report the silent bot list, got nil\n%s", out)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("--orca-timeout must bound the call, took %s", elapsed)
	}
	if !strings.Contains(out, "did not answer within 500ms") {
		t.Fatalf("doctor must show the fixed timeout sentence:\n%s", out)
	}
}

// With a targets file that has no local executor, this computer's Orca CLI is
// not used, so a computer without `orca` (Orca runs only in sandbox VMs) does not
// fail that check. The sbx executor is still checked, and sbx is missing here.
func TestDoctorSkipsTheLocalCLIWhenNoExecutorUsesIt(t *testing.T) {
	doctorEnv(t, "orca-not-on-this-computer")
	t.Setenv("PATH", t.TempDir())
	targets := filepath.Join(t.TempDir(), "targets.json")
	if err := os.WriteFile(targets, []byte(`{"targets":[{"name":"sbx","hops":[{"kind":"sbx","vm":"orca"}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_RELAY_ORCA_TARGETS", targets)

	out, err := captureStdout(t, func() error { return doctorCommand(nil) })
	if err == nil {
		t.Fatalf("the missing sbx must fail doctor:\n%s", out)
	}
	if !strings.Contains(out, "ok\torca CLI\tnot used here") {
		t.Fatalf("the local CLI check must say it is not used:\n%s", out)
	}
	if !strings.Contains(out, "FAIL\texecutor sbx\tsbx is not on this computer") {
		t.Fatalf("the sbx executor must be reported missing:\n%s", out)
	}
	if strings.Contains(out, "bot list") {
		t.Fatalf("no bot list may run for the unused local CLI:\n%s", out)
	}
}
