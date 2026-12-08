package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/relay/fake"
)

// toolURLFor is the endpoint the daemon builds for a host (token in the path).
func toolURLFor(host string) string {
	return "http://" + host + ":8765/t/token/mcp"
}

func registrarFor(o *fake.Orca, logs *[]string) *toolRegistrar {
	logf := func(format string, args ...any) {
		if logs != nil {
			*logs = append(*logs, fmt.Sprintf(format, args...))
		}
	}
	cli := o.CLI()
	return newToolRegistrar(func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
		return cli.EnsureTool(ctx, bot.Name, urlFor("127.0.0.1"))
	}, toolURLFor, "agent_relay", logf)
}

// Registration is the daemon's job and it is idempotent: the same bot arriving
// in the snapshot again (start-up, hello, bots_refresh) is not registered twice.
func TestToolRegistrarRegistersEachBotOnce(t *testing.T) {
	o := fake.NewOrca("")
	var logs []string
	reg := registrarFor(o, &logs)

	bots := []orca.Bot{
		{ID: fake.DeveloperBotID, Name: "Developer"},
		{ID: "00000000-0000-0000-0000-000000000002", Name: "QA"},
	}
	reg.Ensure(context.Background(), bots)
	reg.Ensure(context.Background(), bots)
	// The hello/bots_refresh snapshots arrive again, possibly out of order.
	reg.Ensure(context.Background(), []orca.Bot{bots[1]})

	if got := o.ToolAdds(); got != 2 {
		t.Fatalf("tool adds = %d, want 2 (one per bot)", got)
	}
	if !o.ToolRegistered("Developer", "agent_relay") || !o.ToolRegistered("QA", "agent_relay") {
		t.Fatal("both bots must be registered")
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "tool agent_relay configured for Developer (available in new bot sessions)") {
		t.Fatalf("the registration must be logged: %s", joined)
	}
	if strings.Contains(joined, "warning:") {
		t.Fatalf("a successful registration must not warn: %s", joined)
	}
}

// A bot the CLI refuses is one warning line, and the next snapshot tries again
// (a bot that was unreachable once may come back).
func TestToolRegistrarWarnsOncePerBatchAndRetriesLater(t *testing.T) {
	o := fake.NewOrca("")
	o.RefuseTools = true
	var logs []string
	reg := registrarFor(o, &logs)

	bots := []orca.Bot{
		{ID: fake.DeveloperBotID, Name: "Developer"},
		{ID: "00000000-0000-0000-0000-000000000002", Name: "QA"},
	}
	reg.Ensure(context.Background(), bots)

	warnings := 0
	for _, line := range logs {
		if strings.Contains(line, "warning: tool registration failed for 2 bot(s)") {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("a failed batch must be one warning line, got %v", logs)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "Can't reach this app.") {
		t.Fatalf("the warning must name the reason: %v", logs)
	}

	// The CLI comes back: the next snapshot registers both.
	o.RefuseTools = false
	before := o.ToolAdds()
	reg.Ensure(context.Background(), bots)
	if got := o.ToolAdds() - before; got != 2 {
		t.Fatalf("the failed bots must be tried again, %d attempts", got)
	}
	if !o.ToolRegistered("Developer", "agent_relay") || !o.ToolRegistered("QA", "agent_relay") {
		t.Fatal("the retry must register both bots")
	}
	// And a third snapshot is silent.
	reg.Ensure(context.Background(), bots)
	if got := o.ToolAdds(); got != before+2 {
		t.Fatalf("registered bots must not be registered again, %d adds", got)
	}
}

// A bot row without an id or a name cannot be registered (the CLI needs the
// name, the daemon keys on the id); it is skipped instead of failing the batch.
func TestToolRegistrarSkipsIncompleteBotRows(t *testing.T) {
	o := fake.NewOrca("")
	var logs []string
	reg := registrarFor(o, &logs)
	reg.Ensure(context.Background(), []orca.Bot{
		{ID: "", Name: "NoID"},
		{ID: fake.DeveloperBotID, Name: ""},
		{ID: fake.DeveloperBotID, Name: "Developer"},
	})
	if got := o.ToolAdds(); got != 1 {
		t.Fatalf("tool adds = %d, want 1", got)
	}
	if strings.Contains(strings.Join(logs, "\n"), "warning:") {
		t.Fatalf("an incomplete row is skipped, not warned about: %v", logs)
	}
}

func TestToolRegistrarOnlyAddsOnceDuringOverlappingSnapshots(t *testing.T) {
	o := fake.NewOrca("")
	bots := []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}}
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	cli := o.CLI()
	registrar := newToolRegistrar(func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
		started <- struct{}{}
		<-release
		return cli.EnsureTool(ctx, bot.Name, urlFor("127.0.0.1"))
	}, toolURLFor, "agent_relay", nil)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		registrar.Ensure(context.Background(), bots)
	}()
	<-started

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		registrar.Ensure(context.Background(), bots)
	}()
	select {
	case <-started:
		t.Error("overlapping snapshot started a second registration")
	case <-secondDone:
	}
	close(release)
	<-firstDone
	<-secondDone
	if got := o.ToolAdds(); got != 1 {
		t.Fatalf("tool adds = %d, want 1", got)
	}
}

// Each executor registers the endpoint for its own host: the registrar asks for
// the host per bot, so a bot in a sandbox VM never gets the loopback address.
func TestToolRegistrarHandsEachBotItsOwnHost(t *testing.T) {
	hosts := map[string]string{}
	reg := newToolRegistrar(func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
		hosts[bot.Name] = urlFor("host.docker.internal")
		return nil
	}, toolURLFor, "agent_relay", nil)
	reg.Ensure(context.Background(), []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}})
	if got := hosts["Developer"]; got != "http://host.docker.internal:8765/t/token/mcp" {
		t.Fatalf("endpoint = %q", got)
	}
}
