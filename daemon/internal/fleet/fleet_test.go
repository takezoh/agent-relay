package fleet

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

const (
	developerID = "c915bfa1-c423-4deb-96f3-3552d45f0222"
	coachID     = "4bc7ee8a-608c-4d60-b69e-3048705c27fa"
)

// fakeExecutor stands in for one executor (local, sbx). It answers the CLI
// calls the fleet makes and records them, so a test can see which executor got
// which command.
type fakeExecutor struct {
	name string
	bots string // raw `bot list --json` stdout, or "" for a failing list
	// worker answers `orchestration worker-show`; nil gives a minimal record.
	worker func(args []string) string
	mu     sync.Mutex
	calls  [][]string
}

func (f *fakeExecutor) Run(_ context.Context, _ string, args []string, _ []byte) (orca.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), args...))
	f.mu.Unlock()
	switch {
	case len(args) >= 2 && args[0] == "bot" && args[1] == "list":
		if f.bots == "" {
			return orca.Result{ExitCode: 1, Stderr: []byte("executor unreachable\n")}, nil
		}
		return orca.Result{Stdout: []byte(f.bots)}, nil
	case len(args) >= 3 && args[0] == "bot" && args[1] == "item" && args[2] == "list":
		return orca.Result{Stdout: []byte(`{"ok":true,"result":{"items":[],"nextCursor":null}}`)}, nil
	case len(args) >= 3 && args[0] == "bot" && args[1] == "item" && args[2] == "show":
		return orca.Result{Stdout: []byte(`{"ok":true,"result":{"item":{},"events":[]}}`)}, nil
	case len(args) >= 2 && args[0] == "orchestration" && args[1] == "worker-show" && f.worker != nil:
		return orca.Result{Stdout: []byte(f.worker(args))}, nil
	case len(args) >= 2 && args[0] == "orchestration" && args[1] == "worker-show":
		return orca.Result{Stdout: []byte(`{"ok":true,"result":{"dispatchId":"ctx_0000000000a1","state":"ready"}}`)}, nil
	case len(args) >= 2 && args[0] == "orchestration" && args[1] == "send":
		return orca.Result{Stdout: []byte(`{"ok":true,"result":{"messageId":"msg_` + f.name + `"}}`)}, nil
	case len(args) >= 3 && args[0] == "bot" && args[1] == "tools" && args[2] == "--bot":
		return orca.Result{Stdout: []byte(`{"ok":true,"result":{"own":[]}}`)}, nil
	case len(args) >= 3 && args[0] == "bot" && args[1] == "tools" && args[2] == "add":
		return orca.Result{Stdout: []byte(`{"ok":true,"result":{}}`)}, nil
	}
	return orca.Result{ExitCode: 2, Stderr: []byte("unexpected: " + strings.Join(args, " "))}, nil
}

func (f *fakeExecutor) sends() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, c := range f.calls {
		if len(c) >= 2 && c[0] == "orchestration" && c[1] == "send" {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeExecutor) all() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.calls...)
}

func botsJSON(bots ...string) string {
	return `{"ok":true,"result":{"bots":[` + strings.Join(bots, ",") + `]}}`
}

func bot(id, name, server string) string {
	s := "null"
	if server != "" {
		s = `"` + server + `"`
	}
	return `{"id":"` + id + `","name":"` + name + `","server":` + s + `}`
}

func cli(f *fakeExecutor) *orca.OrcaCliAdapter {
	c := orca.New("orca")
	c.Runner = f
	c.Timeout = time.Second
	c.SendTimeout = time.Second
	c.DirectOnly = true
	return c
}

// toolHostFor is the host an executor's bots use to reach the Local MCP server:
// the sbx executor is a VM, the others run on this computer.
func toolHostFor(name string) string {
	if name == "sbx" {
		return "host.docker.internal"
	}
	return "127.0.0.1"
}

// urlFor is the endpoint for a host, as the daemon builds it.
func urlFor(host string) string {
	return "http://" + host + ":8765/t/x/mcp"
}

func newFleet(t *testing.T, execs ...*fakeExecutor) (*Fleet, map[string]*fakeExecutor) {
	t.Helper()
	var targets []Target
	byName := map[string]*fakeExecutor{}
	for _, e := range execs {
		targets = append(targets, Target{Name: e.name, Cli: cli(e), ToolHost: toolHostFor(e.name)})
		byName[e.name] = e
	}
	f, err := New(targets, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return f, byName
}

// The Windows case: the local Orca lists Developer only through the sbx server,
// and the sbx executor's own Orca holds it directly. The send goes to the sbx
// executor with no --on.
func TestSendGoesThroughTheExecutorThatHoldsTheBotDirectly(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(developerID, "Developer", "orca.sbx"))}
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON(bot(developerID, "Developer", ""))}
	f, execs := newFleet(t, local, sbx)

	if _, err := f.BotList(context.Background()); err != nil {
		t.Fatalf("BotList: %v", err)
	}
	if _, err := f.SendDetailed(context.Background(), orca.SendRequest{BotUUID: developerID, Subject: "s", Body: "b"}); err != nil {
		t.Fatalf("SendDetailed: %v", err)
	}
	if got := len(execs["local"].sends()); got != 0 {
		t.Fatalf("local executor must not send to a bot it only sees through a server; got %d sends", got)
	}
	sends := execs["sbx"].sends()
	if len(sends) != 1 {
		t.Fatalf("sbx sends = %d, want 1", len(sends))
	}
	for _, a := range sends[0] {
		if a == "--on" {
			t.Fatalf("the routed send must not use --on: %q", sends[0])
		}
	}
}

// The read tools go to the executor that holds the bot directly, with no
// --environment, and a missing bot triggers one re-read to route it.
func TestReadsGoThroughTheExecutorThatHoldsTheBotWithoutEnvironment(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(coachID, "Wellness Coach", ""))}
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON(bot(developerID, "Developer", ""))}
	f, execs := newFleet(t, local, sbx)
	ctx := context.Background()
	developer := orca.Bot{ID: developerID, Name: "Developer"}

	if _, err := f.ItemList(ctx, developer, []string{"needs_you"}, 50); err != nil {
		t.Fatalf("ItemList: %v", err)
	}
	if _, err := f.ItemShow(ctx, developer, 12, ""); err != nil {
		t.Fatalf("ItemShow: %v", err)
	}
	if _, err := f.WorkerShow(ctx, developer, "ctx_0000000000a1"); err != nil {
		t.Fatalf("WorkerShow: %v", err)
	}

	var sawList, sawShow, sawWorker, sawEnv bool
	for _, call := range execs["sbx"].all() {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "bot item list") {
			sawList = strings.Contains(joined, "--bot Developer")
		}
		if strings.Contains(joined, "bot item show 12") {
			sawShow = true
		}
		if strings.Contains(joined, "orchestration worker-show --dispatch ctx_0000000000a1") {
			sawWorker = true
		}
		if strings.Contains(joined, "--environment") {
			sawEnv = true
		}
	}
	if !sawList || !sawShow || !sawWorker || sawEnv {
		t.Fatalf("sbx calls = %q (list=%v show=%v worker=%v env=%v)", execs["sbx"].all(), sawList, sawShow, sawWorker, sawEnv)
	}
	for _, call := range execs["local"].all() {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "bot item") || strings.Contains(joined, "worker-show") {
			t.Fatalf("local executor must not receive Developer's reads: %q", call)
		}
	}
	// One re-read on the first missing route; subsequent reads use the table.
	botLists := 0
	for _, call := range execs["sbx"].all() {
		if len(call) >= 2 && call[0] == "bot" && call[1] == "list" {
			botLists++
		}
	}
	if botLists != 1 {
		t.Fatalf("sbx bot list calls = %d, want 1 (one re-read when the bot was missing)", botLists)
	}
}

func TestBotListIsTheUnionOfDirectRoutesSorted(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(coachID, "Wellness Coach", ""), bot(developerID, "Developer", ""))}
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON(bot(developerID, "Developer", ""), bot("e01f01a9-4743-47d9-ae92-7f824b0d7b6c", "Coodinator", ""))}
	f, _ := newFleet(t, local, sbx)

	bots, err := f.BotList(context.Background())
	if err != nil {
		t.Fatalf("BotList: %v", err)
	}
	var names []string
	for _, b := range bots {
		names = append(names, b.Name)
	}
	if want := []string{"Coodinator", "Developer", "Wellness Coach"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	// The bot held by both is routed to the first executor in the configured order.
	table, _ := f.Table()
	if got := table.Routes[developerID].Target; got != "local" {
		t.Fatalf("Developer routed through %q, want local (first in order)", got)
	}
}

func TestOneFailingExecutorDoesNotHideTheOthers(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(coachID, "Wellness Coach", ""))}
	sbx := &fakeExecutor{name: "sbx"} // bot list fails
	f, _ := newFleet(t, local, sbx)

	bots, err := f.BotList(context.Background())
	if err != nil {
		t.Fatalf("BotList with one executor up must succeed: %v", err)
	}
	if len(bots) != 1 {
		t.Fatalf("bots = %+v", bots)
	}
	table, _ := f.Table()
	if len(table.Unreachable) != 1 || table.Unreachable[0].Target != "sbx" || !strings.Contains(table.Unreachable[0].Reason, "bot list failed") {
		t.Fatalf("unreachable = %+v", table.Unreachable)
	}
}

func TestBotListFailsWhenNoExecutorAnswers(t *testing.T) {
	f, _ := newFleet(t, &fakeExecutor{name: "local"}, &fakeExecutor{name: "sbx"})
	if _, err := f.BotList(context.Background()); err == nil {
		t.Fatal("no executor answered: BotList must return an error so the resolver keeps its cache")
	}
}

func TestUnknownBotIsRefusedWithAReasonAndNoSend(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(coachID, "Wellness Coach", ""))}
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON()}
	f, execs := newFleet(t, local, sbx)

	_, err := f.SendDetailed(context.Background(), orca.SendRequest{BotUUID: developerID, Subject: "s", Body: "b"})
	if orca.ReasonOf(err) != orca.ReasonNotFound {
		t.Fatalf("reason = %q, want not_found; err=%v", orca.ReasonOf(err), err)
	}
	if orca.OutcomeOf(err) != orca.OutcomeRefused {
		t.Fatalf("nothing was sent, outcome must be refused, got %v", orca.OutcomeOf(err))
	}
	for name, e := range execs {
		if n := len(e.sends()); n != 0 {
			t.Fatalf("%s sent %d messages for an unroutable bot", name, n)
		}
	}
}

// A bot that exists only behind another server gets its reason in the error.
func TestServerOnlyBotExplainsWhyItIsNotSendable(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(developerID, "Developer", "orca.sbx"))}
	f, _ := newFleet(t, local)

	_, err := f.SendDetailed(context.Background(), orca.SendRequest{BotUUID: developerID, Subject: "s", Body: "b"})
	if err == nil || !strings.Contains(err.Error(), "orca.sbx") {
		t.Fatalf("the error must name the server the bot lives on: %v", err)
	}
}

func TestEnsureToolRunsOnTheHoldingExecutorOnly(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(coachID, "Wellness Coach", ""))}
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON(bot(developerID, "Developer", ""))}
	f, execs := newFleet(t, local, sbx)
	if _, err := f.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	if err := f.EnsureTool(context.Background(), orca.Bot{ID: developerID, Name: "Developer"}, urlFor); err != nil {
		t.Fatalf("EnsureTool: %v", err)
	}
	if len(local.all()) != 1 { // only the bot list of the refresh
		t.Fatalf("local executor was called for Developer's tool: %q", local.all())
	}
	var sawAdd bool
	for _, c := range execs["sbx"].all() {
		if len(c) >= 3 && c[1] == "tools" && c[2] == "add" {
			sawAdd = true
		}
	}
	if !sawAdd {
		t.Fatalf("sbx executor should have received the tool add: %q", execs["sbx"].all())
	}
}

// Each executor's bots get the endpoint for their own host: a bot in the sbx VM
// reaches the computer through host.docker.internal, a local bot through loopback.
func TestEnsureToolUsesTheExecutorsOwnToolHost(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(coachID, "Wellness Coach", ""))}
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON(bot(developerID, "Developer", ""))}
	f, execs := newFleet(t, local, sbx)
	if _, err := f.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if err := f.EnsureTool(context.Background(), orca.Bot{ID: developerID, Name: "Developer"}, urlFor); err != nil {
		t.Fatalf("EnsureTool Developer: %v", err)
	}
	if err := f.EnsureTool(context.Background(), orca.Bot{ID: coachID, Name: "Wellness Coach"}, urlFor); err != nil {
		t.Fatalf("EnsureTool Coach: %v", err)
	}
	if !hasAddWith(execs["sbx"].all(), "http://host.docker.internal:8765/t/x/mcp") {
		t.Fatalf("sbx bot must get the host.docker.internal endpoint: %q", execs["sbx"].all())
	}
	if !hasAddWith(local.all(), "http://127.0.0.1:8765/t/x/mcp") {
		t.Fatalf("local bot must get the loopback endpoint: %q", local.all())
	}
}

// An executor with a relayd path gives its bots the stdio relay command around
// the endpoint (Orca refuses the plain-http URL there); the others keep the URL.
func TestEnsureToolGivesTheStdioCommandWhereTheExecutorNamesRelayd(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(coachID, "Wellness Coach", ""))}
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON(bot(developerID, "Developer", ""))}
	f, err := New([]Target{
		{Name: "local", Cli: cli(local), ToolHost: toolHostFor("local")},
		{Name: "sbx", Cli: cli(sbx), ToolHost: toolHostFor("sbx"), ToolRelayd: "/home/agent/.local/lib/agent-relay/relayd"},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := f.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	for _, b := range []orca.Bot{{ID: developerID, Name: "Developer"}, {ID: coachID, Name: "Wellness Coach"}} {
		if err := f.EnsureTool(context.Background(), b, urlFor); err != nil {
			t.Fatalf("EnsureTool %s: %v", b.Name, err)
		}
	}
	want := orca.StdioToolSource("/home/agent/.local/lib/agent-relay/relayd", "http://host.docker.internal:8765/t/x/mcp")
	if !strings.HasPrefix(want, "AGENT_RELAY_MCP_TOKEN=x /home/agent/.local/lib/agent-relay/relayd mcp-stdio --url http://host.docker.internal:8765/mcp ") {
		t.Fatalf("source = %q", want)
	}
	if !hasAddWith(sbx.all(), want) {
		t.Fatalf("sbx bot must get the stdio command %q: %q", want, sbx.all())
	}
	if !hasAddWith(local.all(), "http://127.0.0.1:8765/t/x/mcp") {
		t.Fatalf("local bot must keep the loopback endpoint: %q", local.all())
	}
}

func hasAddWith(calls [][]string, url string) bool {
	for _, c := range calls {
		if len(c) >= 3 && c[1] == "tools" && c[2] == "add" && slices.Contains(c, url) {
			return true
		}
	}
	return false
}

func TestNewRejectsAnExecutorWithoutToolHost(t *testing.T) {
	_, err := New([]Target{{Name: "local", Cli: cli(&fakeExecutor{name: "local"})}}, nil)
	if err == nil || !strings.Contains(err.Error(), "no tool host") {
		t.Fatalf("want a tool host error, got %v", err)
	}
}

func TestEnsureToolForUnroutableBotIsAnError(t *testing.T) {
	f, _ := newFleet(t, &fakeExecutor{name: "local", bots: botsJSON()})
	if _, err := f.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	err := f.EnsureTool(context.Background(), orca.Bot{ID: developerID, Name: "Developer"}, urlFor)
	if err == nil {
		t.Fatal("expected an error for a bot no executor holds")
	}
}

func TestNewRejectsBadTargetSets(t *testing.T) {
	local := cli(&fakeExecutor{name: "local"})
	cases := map[string][]Target{
		"none":      nil,
		"duplicate": {{Name: "a", Cli: local}, {Name: "a", Cli: local}},
		"no name":   {{Name: " ", Cli: local}},
		"no cli":    {{Name: "a"}},
	}
	for name, targets := range cases {
		if _, err := New(targets, nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// Keep errors.Is usable on a total failure, so callers can tell a timeout apart.
func TestTotalFailureKeepsTheCause(t *testing.T) {
	f, _ := newFleet(t, &fakeExecutor{name: "local"})
	_, err := f.Refresh(context.Background())
	if err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("refresh error = %v", err)
	}
}

// Production's shape (--orca-targets, every executor DirectOnly): a bot held
// by this computer's executor runs a worker on the paired server. This
// computer's Orca keeps only a summary of it, so the holding executor reads it
// again through its pairing, and get_worker sees the agent's state.
func TestAWorkerOnThePairedServerIsReadThereByTheHoldingExecutor(t *testing.T) {
	local := &fakeExecutor{name: "local", bots: botsJSON(bot(coachID, "Wellness Coach", ""))}
	local.worker = func(args []string) string {
		if strings.Contains(strings.Join(args, " "), "--environment orca.sbx") {
			return `{"ok":true,"result":{"worker":{"dispatchId":"ctx_0000000000b1","state":"ready","stage":"input_accepted"},"projection":{"liveness":{"verdict":"live"},"stage":{"activity":"blocked"}},"observation":{"status":"live"}}}`
		}
		return `{"ok":true,"result":{"worker":{"dispatchId":"ctx_0000000000b1","state":"ready","stage":"server_record"},"projection":null,"observation":{"status":"unverifiable"},"server":{"name":"orca.sbx"}}}`
	}
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON(bot(developerID, "Developer", ""))}
	f, execs := newFleet(t, local, sbx)
	if _, err := f.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	worker, err := f.WorkerShow(context.Background(), orca.Bot{ID: coachID, Name: "Wellness Coach"}, "ctx_0000000000b1")
	if err != nil || worker.Liveness != "live" || worker.AgentState != "blocked" {
		t.Fatalf("worker = %+v, %v", worker, err)
	}
	var reads []string
	for _, call := range execs["local"].all() {
		if len(call) >= 2 && call[0] == "orchestration" && call[1] == "worker-show" {
			reads = append(reads, strings.Join(call, " "))
		}
	}
	want := []string{
		"orchestration worker-show --dispatch ctx_0000000000b1 --json --full",
		"orchestration worker-show --dispatch ctx_0000000000b1 --environment orca.sbx --json --full",
	}
	if !slices.Equal(reads, want) {
		t.Fatalf("local worker reads = %q, want %q", reads, want)
	}
	for _, call := range execs["sbx"].all() {
		if strings.Contains(strings.Join(call, " "), "worker-show") {
			t.Fatalf("the sbx executor must not read another executor's bot's worker: %q", call)
		}
	}
}
