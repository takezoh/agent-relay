package main

// Delivery to the Home Chat, end to end: every send names no chat, so Orca puts
// the mail in the bot's Home Chat whatever relay thread it belongs to. Both
// executors are covered: this computer's Orca, and Orca inside a sandbox VM
// reached through `sbx exec -i`.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device/fake"
	"github.com/takezoh/agent-relay/daemon/internal/fleet"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
)

// localExecutor is the daemon without executors: this computer's Orca.
func localExecutor(o *fake.Orca) localSetup {
	cli := o.CLI()
	return localSetup{
		port: cli,
		ensure: func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
			return cli.EnsureTool(ctx, bot.Name, urlFor(localmcp.LoopbackHost))
		},
	}
}

// sbxExecutor is one executor whose Orca runs in the sandbox VM "orca", built
// as buildFleet builds it, with the hop's process replaced by the fake VM.
func sbxExecutor(t *testing.T, vm *fake.SbxVM) localSetup {
	t.Helper()
	cli := orca.New(vm.OrcaBin)
	cli.Runner = orca.HopRunner{Hops: []orca.Hop{orca.SbxHop{VM: vm.Name}}, Exec: vm}
	cli.DirectOnly = true
	cli.Timeout = 5 * time.Second
	cli.SendTimeout = 5 * time.Second
	cli.Log = func(string, ...any) {}
	fl, err := fleet.New([]fleet.Target{{Name: "sbx", Cli: cli, ToolHost: sandboxHost}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return localSetup{port: fl, ensure: fl.EnsureTool}
}

// waitNotice waits for the next notification. The device never acknowledges,
// so "handed over" is counted by the sends Orca received, not by read state.
func waitNotice(t *testing.T, d *localDaemon, want int) {
	t.Helper()
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.orca.Sent()) >= want }) {
		t.Fatalf("not handed over: sent = %+v", d.orca.Sent())
	}
}

func TestEveryMessageGoesToTheHomeChat(t *testing.T) {
	for _, executor := range []string{"local", "sbx"} {
		t.Run(executor, func(t *testing.T) {
			o := fake.NewOrca("")
			vm := &fake.SbxVM{Name: "orca", OrcaBin: "/home/agent/.orca/cli/bin/orca", Orca: o}
			setup := localExecutor(o)
			if executor == "sbx" {
				setup = sbxExecutor(t, vm)
			}
			d := startWith(t, o, setup)

			root := d.router.Store(fake.DeveloperBotID, sender, "first")
			waitNotice(t, d, 1)
			second := d.router.StoreInThread(fake.DeveloperBotID, sender, "second", root)
			waitNotice(t, d, 2)
			third := d.router.Store(fake.DeveloperBotID, sender, "another thread")
			waitNotice(t, d, 3)

			sent := o.Sent()
			if len(sent) != 3 {
				t.Fatalf("sends = %+v", sent)
			}
			for i, s := range sent {
				for _, a := range s.Args {
					if a == "--chat" || a == "--full" {
						t.Fatalf("a send must name no chat: %q", s.Args)
					}
				}
				if !strings.Contains(s.Body, []string{root, second, third}[i]) {
					t.Fatalf("the mail must carry the message id: %q", s.Body)
				}
			}
			if executor == "sbx" && vm.Hopped() == 0 {
				t.Fatal("the sbx executor's commands did not go through the hop")
			}
		})
	}
}

// A send that timed out after Orca took it is repeated under the same request
// id, and Orca replays the first send instead of delivering twice.
func TestAResentMessageIsReplayedNotDeliveredTwice(t *testing.T) {
	o := fake.NewOrca("")
	o.TimeoutAfterDelivery = 1
	setup := localExecutor(o)
	setup.port.(*orca.OrcaCliAdapter).SendTimeout = 300 * time.Millisecond
	d := startWith(t, o, setup)
	d.router.Store(fake.DeveloperBotID, sender, "first")
	// The first send times out after Orca took it; the next notify resends.
	if !fake.WaitFor(10*time.Second, func() bool { return len(o.Attempts()) >= 1 }) {
		t.Fatal("no send")
	}
	d.router.Notify(fake.DeveloperBotID)
	if !fake.WaitFor(5*time.Second, func() bool { return o.Replays() >= 1 }) {
		t.Fatalf("the resend never reached Orca: sent = %+v", o.Sent())
	}

	if len(o.Sent()) != 1 || o.Replays() < 1 {
		t.Fatalf("sent = %+v, replays = %d", o.Sent(), o.Replays())
	}
}

// A bot's worker that runs on the paired server, read through the daemon
// without executors and through one executor built as buildFleet builds every
// executor of an executors file (DirectOnly, as in production): the Orca keeps
// only a summary of the worker, so both read it again on the server, and
// get_worker and list_items with worker_waits say it waits on a human. Two
// executors, as production has, are covered in internal/fleet.
func TestAWorkerOnThePairedServerIsReadWithAndWithoutExecutors(t *testing.T) {
	for _, executor := range []string{"local", "sbx"} {
		t.Run(executor, func(t *testing.T) {
			o := fake.NewOrca("")
			o.SetItems("Developer", []orca.Item{{Number: 7, Title: "Fix", Status: "in_progress",
				Links: []orca.ItemLink{{Kind: "dispatch", Ref: "ctx_0000000000c1", State: "working"}}}})
			o.SetWorker("ctx_0000000000c1", orca.Worker{DispatchID: "ctx_0000000000c1", State: "ready", Stage: "input_accepted",
				Liveness: "live", AgentState: "blocked", Server: "orca.sbx"})
			vm := &fake.SbxVM{Name: "orca", OrcaBin: "/home/agent/.orca/cli/bin/orca", Orca: o}
			setup := localExecutor(o)
			if executor == "sbx" {
				setup = sbxExecutor(t, vm)
			}
			d := startWith(t, o, setup)

			d.router.ToolCall("tc_worker", "get_worker", "ws:test/"+fake.DeveloperBotID,
				map[string]any{"bot": fake.DeveloperBotID, "dispatch": "ctx_0000000000c1"}, 5000)
			d.router.ToolCall("tc_list", "list_items", "ws:test/"+fake.DeveloperBotID,
				map[string]any{"bots": []string{fake.DeveloperBotID}, "worker_waits": true}, 5000)
			if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.ToolResults()) == 2 }) {
				t.Fatal("the device did not answer both tool calls")
			}
			answers := map[string]map[string]any{}
			for _, result := range d.router.ToolResults() {
				var call struct {
					StructuredContent map[string]any `json:"structuredContent"`
				}
				if err := json.Unmarshal(result.Result, &call); err != nil || !result.OK {
					t.Fatalf("tool_result = %+v (%v)", result, err)
				}
				answers[result.CallID] = call.StructuredContent
			}
			if got := answers["tc_worker"]; got["liveness"] != "live" || got["activity"] != "blocked" || got["waiting_on_human"] != "yes" {
				t.Fatalf("get_worker = %v", got)
			}
			raw, _ := json.Marshal(answers["tc_list"])
			if !strings.Contains(string(raw), `"dispatch":"ctx_0000000000c1"`) || !strings.Contains(string(raw), `"waiting_on_human":"yes"`) {
				t.Fatalf("list_items with worker_waits = %s", raw)
			}
		})
	}
}
