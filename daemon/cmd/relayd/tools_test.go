package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device/fake"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
)

const qaBotID = "00000000-0000-4000-8000-000000000002"

// toolURLFor is the endpoint the daemon builds for a bot: its token in the path.
func toolURLFor(tokens *localmcp.Tokens) func(host, agentID string) (string, bool) {
	return func(host, agentID string) (string, bool) {
		token, ok := tokens.Token(agentID)
		if !ok {
			return "", false
		}
		return "http://" + host + ":8765/t/" + token + "/mcp", true
	}
}

func registrarFor(o *fake.Orca, logs *[]string) (*toolRegistrar, *localmcp.Tokens) {
	logf := func(format string, args ...any) {
		if logs != nil {
			*logs = append(*logs, fmt.Sprintf(format, args...))
		}
	}
	tokens, _ := localmcp.OpenTokens("")
	cli := o.CLI()
	return newToolRegistrar(func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
		return cli.EnsureTool(ctx, bot.Name, urlFor("127.0.0.1"))
	}, toolURLFor(tokens), tokens, "agent_relay", true, logf), tokens
}

func agentIDs(agents []contract.Agent) []string {
	out := make([]string, 0, len(agents))
	for _, agent := range agents {
		out = append(out, agent.AgentID)
	}
	return out
}

// Registration is the daemon's job and it is idempotent: the same bot in the
// next snapshot (hello, agents_refresh) is declared again without registering
// it again. Each bot's URL carries its own token.
func TestDeclareRegistersEachBotOnceWithItsOwnToken(t *testing.T) {
	o := fake.NewOrca("")
	var logs []string
	reg, tokens := registrarFor(o, &logs)
	bots := []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}, {ID: qaBotID, Name: "QA"}}

	for range 2 {
		if got := agentIDs(reg.Declare(context.Background(), bots)); strings.Join(got, ",") != fake.DeveloperBotID+","+qaBotID {
			t.Fatalf("declared = %v", got)
		}
	}
	if got := o.ToolAdds(); got != 2 {
		t.Fatalf("tool adds = %d, want 2 (one per bot)", got)
	}
	devToken, _ := tokens.Token(fake.DeveloperBotID)
	qaToken, _ := tokens.Token(qaBotID)
	if devToken == qaToken || !strings.Contains(o.ToolURL("Developer", "agent_relay"), "/t/"+devToken+"/mcp") ||
		!strings.Contains(o.ToolURL("QA", "agent_relay"), "/t/"+qaToken+"/mcp") {
		t.Fatalf("each bot must get its own token in its URL: %q %q", o.ToolURL("Developer", "agent_relay"), o.ToolURL("QA", "agent_relay"))
	}
	if _, ok := tokens.Lookup(devToken); !ok {
		t.Fatal("a declared bot's token must resolve")
	}
	if strings.Contains(strings.Join(logs, "\n"), "warning:") {
		t.Fatalf("a successful registration must not warn: %v", logs)
	}
}

// A bot whose registration fails cannot answer, so it is not declared (Q2). It
// is retried at the next snapshot and declared once it succeeds.
func TestDeclareLeavesOutABotThatCannotBeRegisteredAndRetries(t *testing.T) {
	o := fake.NewOrca("")
	o.RefuseTools = true
	var logs []string
	reg, tokens := registrarFor(o, &logs)
	bots := []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}}

	if got := reg.Declare(context.Background(), bots); len(got) != 0 {
		t.Fatalf("an unregistered bot must not be declared: %v", got)
	}
	token, _ := tokens.Token(fake.DeveloperBotID)
	if _, ok := tokens.Lookup(token); ok {
		t.Fatal("an undeclared bot's token must not resolve")
	}
	if !strings.Contains(strings.Join(logs, "\n"), "warning: tool registration failed for 1 bot(s) (Developer)") {
		t.Fatalf("the failure must be one warning naming the bot: %v", logs)
	}

	o.RefuseTools = false
	if got := agentIDs(reg.Declare(context.Background(), bots)); len(got) != 1 {
		t.Fatalf("the retry must declare the bot: %v", got)
	}
}

// Orca's `bot tools` list fails when its live Claude Code tool check does not
// stop ("tool check is still closing"). That check is not the registration, so
// the bot is still registered (add, or remove and add when the name is taken)
// and declared, with no warning, at the first snapshot and after a restart.
func TestDeclareRegistersABotWhoseToolCheckDoesNotClose(t *testing.T) {
	o := fake.NewOrca("")
	o.ToolCheckStuck = true
	bots := []orca.Bot{{ID: fake.DeveloperBotID, Name: "ToolSmith"}}

	for run := range 2 { // the second registrar is a restarted relayd: the name is taken
		var logs []string
		reg, tokens := registrarFor(o, &logs)
		if got := agentIDs(reg.Declare(context.Background(), bots)); len(got) != 1 {
			t.Fatalf("run %d: a bot whose tool check fails must still be declared: %v (logs %v)", run, got, logs)
		}
		token, _ := tokens.Token(fake.DeveloperBotID)
		if !strings.Contains(o.ToolURL("ToolSmith", "agent_relay"), "/t/"+token+"/mcp") {
			t.Fatalf("run %d: the registration must carry this run's token: %q", run, o.ToolURL("ToolSmith", "agent_relay"))
		}
		if joined := strings.Join(logs, "\n"); strings.Contains(joined, "warning:") || strings.Contains(joined, "toolNameTaken") {
			t.Fatalf("run %d: no warning may be logged: %v", run, logs)
		}
	}
	if o.ToolRemoves() != 1 {
		t.Fatalf("only the restart replaces the registration, got %d removals", o.ToolRemoves())
	}
}

// Orca's `bot tools add <url>` probes the URL with an MCP initialize before it
// saves the tool, and a 401 there is refused as "This app isn't supported
// yet." The bot's token must therefore answer the handshake before the bot is
// declared, and refuse tool calls until it is. Measured with the real Local MCP
// handler and a fake Orca that probes like orcad.
func TestDeclareRegistersABotThroughOrcasURLProbe(t *testing.T) {
	o := fake.NewOrca("")
	o.ProbeTools = true
	tokens, _ := localmcp.OpenTokens("")
	server, err := localmcp.New(localmcp.Options{Addr: "127.0.0.1:0", Tokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	var logs []string
	cli := o.CLI()
	reg := newToolRegistrar(func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
		return cli.EnsureTool(ctx, bot.Name, urlFor("127.0.0.1"))
	}, func(_, agentID string) (string, bool) {
		token, ok := tokens.Token(agentID)
		return ts.URL + "/t/" + token + "/mcp", ok
	}, tokens, "agent_relay", true, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })

	got := agentIDs(reg.Declare(context.Background(), []orca.Bot{{ID: fake.DeveloperBotID, Name: "ToolSmith"}}))
	if len(got) != 1 {
		t.Fatalf("the probed bot must be registered and declared: %v (logs %v)", got, logs)
	}
	if !tokens.Declared(fake.DeveloperBotID) {
		t.Fatal("the declared bot's token must allow tool calls")
	}
}

// A URL that orcad's probe refuses outright (http to a host other than
// localhost) leaves the bot undeclared with orcad's words in the warning.
func TestDeclareLeavesOutABotWhoseURLOrcaDoesNotAccept(t *testing.T) {
	o := fake.NewOrca("")
	o.ProbeTools = true
	var logs []string
	tokens, _ := localmcp.OpenTokens("")
	cli := o.CLI()
	reg := newToolRegistrar(func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
		return cli.EnsureTool(ctx, bot.Name, urlFor("host.docker.internal"))
	}, toolURLFor(tokens), tokens, "agent_relay", true, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
	if got := reg.Declare(context.Background(), []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}}); len(got) != 0 {
		t.Fatalf("declared = %v", got)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "supported yet") {
		t.Fatalf("the warning must carry orcad's refusal: %v", logs)
	}
}

// The Windows host on 2026-12-10: the tool list fails in Orca's tool check, a
// registration from an earlier run holds an old URL, and Orca words the taken
// name only as a sentence. The registration is replaced and the bot declared.
func TestDeclareReplacesAStaleRegistrationWhenTheListFails(t *testing.T) {
	o := fake.NewOrca("")
	o.ToolCheckStuck = true
	o.TakenAsSentence = true
	o.SetTool("ToolSmith", "agent_relay", "http://127.0.0.1:8765/t/old-token/mcp")
	var logs []string
	reg, tokens := registrarFor(o, &logs)

	if got := agentIDs(reg.Declare(context.Background(), []orca.Bot{{ID: fake.DeveloperBotID, Name: "ToolSmith"}})); len(got) != 1 {
		t.Fatalf("the bot must be declared: %v (logs %v)", got, logs)
	}
	token, _ := tokens.Token(fake.DeveloperBotID)
	if got := o.ToolURL("ToolSmith", "agent_relay"); !strings.Contains(got, "/t/"+token+"/mcp") {
		t.Fatalf("the stale URL must be replaced: %q", got)
	}
	if strings.Contains(strings.Join(logs, "\n"), "warning:") {
		t.Fatalf("no warning may be logged: %v", logs)
	}
}

// A VM bot gets `relayd mcp-stdio` with its token in the environment. A restart
// with the same token keeps the registration (Orca shows the same command and
// arguments), and a new token replaces it.
func TestDeclareRegistersAVMBotThroughMCPStdio(t *testing.T) {
	const relaydInVM = "/home/agent/.local/lib/agent-relay/relayd"
	o := fake.NewOrca("")
	o.ProbeTools = true // orcad probes URL sources only
	bots := []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}}
	register := func(tokens *localmcp.Tokens) []contract.Agent {
		cli := o.CLI()
		reg := newToolRegistrar(func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
			return cli.EnsureTool(ctx, bot.Name, orca.StdioToolSource(relaydInVM, urlFor("host.docker.internal")))
		}, toolURLFor(tokens), tokens, "agent_relay", true, nil)
		return reg.Declare(context.Background(), bots)
	}

	tokens, _ := localmcp.OpenTokens("")
	if got := register(tokens); len(got) != 1 {
		t.Fatalf("the VM bot must be declared: %v", got)
	}
	token, _ := tokens.Token(fake.DeveloperBotID)
	if got := o.ToolURL("Developer", "agent_relay"); !strings.HasPrefix(got, "AGENT_RELAY_MCP_TOKEN="+token+" "+relaydInVM+" mcp-stdio --url http://host.docker.internal:8765/mcp --token-sha256 ") {
		t.Fatalf("registered source = %q", got)
	}
	adds := o.ToolAdds()
	if got := register(tokens); len(got) != 1 || o.ToolAdds() != adds {
		t.Fatalf("a restart with the same token must keep the registration: adds %d -> %d", adds, o.ToolAdds())
	}
	fresh, _ := localmcp.OpenTokens("") // the token file was lost: new tokens
	if got := register(fresh); len(got) != 1 || o.ToolRemoves() != 1 {
		t.Fatalf("a new token must replace the registration: removes %d", o.ToolRemoves())
	}
}

// A bot that left the snapshot is no longer declared, and its token stops
// resolving; it keeps the token for when it comes back.
func TestDeclareWithdrawsABotThatLeftTheSnapshot(t *testing.T) {
	o := fake.NewOrca("")
	reg, tokens := registrarFor(o, nil)
	both := []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}, {ID: qaBotID, Name: "QA"}}
	reg.Declare(context.Background(), both)
	qaToken, _ := tokens.Token(qaBotID)

	if got := agentIDs(reg.Declare(context.Background(), both[:1])); len(got) != 1 || got[0] != fake.DeveloperBotID {
		t.Fatalf("declared = %v", got)
	}
	if _, ok := tokens.Lookup(qaToken); ok {
		t.Fatal("the gone bot's token must stop resolving")
	}
	reg.Declare(context.Background(), both)
	if again, _ := tokens.Token(qaBotID); again != qaToken {
		t.Fatal("a returning bot keeps its token (and its registered URL)")
	}
}

func TestDeclareSkipsIncompleteBotRows(t *testing.T) {
	o := fake.NewOrca("")
	reg, _ := registrarFor(o, nil)
	got := reg.Declare(context.Background(), []orca.Bot{
		{ID: "", Name: "NoID"},
		{ID: fake.DeveloperBotID, Name: ""},
		{ID: fake.DeveloperBotID, Name: "Developer"},
	})
	if len(got) != 1 || o.ToolAdds() != 1 {
		t.Fatalf("declared = %v, adds = %d", got, o.ToolAdds())
	}
}

// With registration off every bot is declared and nothing is registered.
func TestDeclareWithoutRegistrationDeclaresEveryBot(t *testing.T) {
	o := fake.NewOrca("")
	tokens, _ := localmcp.OpenTokens("")
	var logs []string
	reg := newToolRegistrar(func(context.Context, orca.Bot, func(string) string) error {
		t.Fatal("registration is off")
		return nil
	}, toolURLFor(tokens), tokens, "agent_relay", false, func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	got := reg.Declare(context.Background(), []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}})
	if len(got) != 1 || o.ToolAdds() != 0 {
		t.Fatalf("declared = %v", got)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "tool registration is off") {
		t.Fatalf("the operator must be told: %v", logs)
	}
}

// Each executor registers the endpoint for its own host: the registrar asks
// for the host per bot, so a bot in a sandbox VM never gets the loopback name.
func TestDeclareHandsEachBotItsOwnHost(t *testing.T) {
	tokens, _ := localmcp.OpenTokens("")
	hosts := map[string]string{}
	reg := newToolRegistrar(func(_ context.Context, bot orca.Bot, urlFor func(string) string) error {
		hosts[bot.Name] = urlFor("host.docker.internal")
		return nil
	}, toolURLFor(tokens), tokens, "agent_relay", true, nil)
	reg.Declare(context.Background(), []orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}})
	token, _ := tokens.Token(fake.DeveloperBotID)
	if got := hosts["Developer"]; got != "http://host.docker.internal:8765/t/"+token+"/mcp" {
		t.Fatalf("endpoint = %q", got)
	}
}
