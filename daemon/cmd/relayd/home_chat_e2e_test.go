package main

// Delivery to the Home Chat, end to end: every send names no chat, so Orca puts
// the mail in the bot's Home Chat whatever relay thread it belongs to. Both
// executors are covered: this computer's Orca, and Orca inside a sandbox VM
// reached through `sbx exec -i`.

import (
	"context"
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

func waitHandedOver(t *testing.T, d *localDaemon) {
	t.Helper()
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.Unread(fake.DeveloperBotID)) == 0 }) {
		t.Fatalf("not handed over: unread = %+v", d.router.Unread(fake.DeveloperBotID))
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
			waitHandedOver(t, d)
			d.router.StoreInThread(fake.DeveloperBotID, sender, "second", root)
			waitHandedOver(t, d)
			d.router.Store(fake.DeveloperBotID, sender, "another thread")
			waitHandedOver(t, d)

			sent := o.Sent()
			if len(sent) != 3 {
				t.Fatalf("sends = %+v", sent)
			}
			for _, s := range sent {
				for _, a := range s.Args {
					if a == "--chat" || a == "--full" {
						t.Fatalf("a send must name no chat: %q", s.Args)
					}
				}
				if !strings.Contains(s.Body, "mcp__agent_relay__send_message") || strings.Contains(s.Body, "orchestration reply --id") {
					t.Fatalf("the mail must say to answer with the tool only: %q", s.Body)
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
	waitHandedOver(t, d)

	if len(o.Sent()) != 1 || o.Replays() < 1 {
		t.Fatalf("sent = %+v, replays = %d", o.Sent(), o.Replays())
	}
}
