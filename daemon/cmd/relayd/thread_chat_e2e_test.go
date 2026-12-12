package main

// Thread chats end to end: a relay thread's first message starts a new chat on
// the bot (`--chat new`, which loads the tool), the rest of the thread goes to
// that chat (`--chat <id>`), a gone chat starts the thread over, and the
// mapping survives a restart. Both executors are covered: this computer's Orca,
// and Orca inside a sandbox VM reached through `sbx exec -i`.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device/fake"
	"github.com/takezoh/agent-relay/daemon/internal/fleet"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
	"github.com/takezoh/agent-relay/daemon/internal/threadchat"
)

func openChats(t *testing.T, path string) *threadchat.Book {
	t.Helper()
	book, err := threadchat.Open(threadchat.FileStore{Path: path}, threadchat.DefaultRetention, nil)
	if err != nil {
		t.Fatalf("thread chats: %v", err)
	}
	return book
}

// localExecutor is the daemon without executors: this computer's Orca.
func localExecutor(o *fake.Orca, chats *threadchat.Book) localSetup {
	cli := o.CLI()
	return localSetup{
		port: cli,
		ensure: func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
			return cli.EnsureTool(ctx, bot.Name, urlFor(localmcp.LoopbackHost))
		},
		chats: chats,
	}
}

// sbxExecutor is one executor whose Orca runs in the sandbox VM "orca", built
// as buildFleet builds it, with the hop's process replaced by the fake VM.
func sbxExecutor(t *testing.T, vm *fake.SbxVM, chats *threadchat.Book) localSetup {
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
	return localSetup{port: fl, ensure: fl.EnsureTool, chats: chats}
}

func waitHandedOver(t *testing.T, d *localDaemon) {
	t.Helper()
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.Unread(fake.DeveloperBotID)) == 0 }) {
		t.Fatalf("not handed over: unread = %+v", d.router.Unread(fake.DeveloperBotID))
	}
}

func TestEachThreadRunsInAChatOfItsOwn(t *testing.T) {
	for _, executor := range []string{"local", "sbx"} {
		t.Run(executor, func(t *testing.T) {
			o := fake.NewOrca("")
			vm := &fake.SbxVM{Name: "orca", OrcaBin: "/home/agent/.orca/cli/bin/orca", Orca: o}
			chats := openChats(t, filepath.Join(t.TempDir(), threadchat.DefaultFileName))
			setup := localExecutor(o, chats)
			if executor == "sbx" {
				setup = sbxExecutor(t, vm, chats)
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
			if sent[0].Chat != "new" || !sent[0].Full || sent[0].LandedIn == "" {
				t.Fatalf("a thread's first message must start a new chat: %+v", sent[0])
			}
			if sent[1].Chat != sent[0].LandedIn {
				t.Fatalf("the thread's next message went to %q, want its chat %q", sent[1].Chat, sent[0].LandedIn)
			}
			if sent[2].Chat != "new" || sent[2].LandedIn == sent[0].LandedIn {
				t.Fatalf("another thread must start its own chat: %+v", sent[2])
			}
			for _, s := range sent {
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

func TestAGoneChatStartsTheThreadOverInANewChat(t *testing.T) {
	o := fake.NewOrca("")
	d := startWith(t, o, localExecutor(o, openChats(t, filepath.Join(t.TempDir(), threadchat.DefaultFileName))))

	root := d.router.Store(fake.DeveloperBotID, sender, "first")
	waitHandedOver(t, d)
	first := o.Sent()[0].LandedIn
	o.CloseChat(first)
	d.router.StoreInThread(fake.DeveloperBotID, sender, "after the chat was closed", root)
	waitHandedOver(t, d)
	d.router.StoreInThread(fake.DeveloperBotID, sender, "and once more", root)
	waitHandedOver(t, d)

	sent := o.Sent()
	if len(sent) != 3 {
		t.Fatalf("sends = %+v (one delivery per message)", sent)
	}
	if sent[1].Chat != "new" || sent[1].LandedIn == first {
		t.Fatalf("after the refusal the thread must start a new chat: %+v", sent[1])
	}
	if sent[2].Chat != sent[1].LandedIn {
		t.Fatalf("the thread must continue in its new chat: %+v", sent[2])
	}
	attempts := o.Attempts()
	if len(attempts) != 4 || attempts[1].Chat != first {
		t.Fatalf("attempts = %+v, want the refused send to the gone chat before the new one", attempts)
	}
}

// A restart keeps each thread's chat: the file in the state directory is read
// back, and the thread continues where it was.
func TestAThreadKeepsItsChatAcrossARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), threadchat.DefaultFileName)
	o := fake.NewOrca("")

	first := startWith(t, o, localExecutor(o, openChats(t, path)))
	root := first.router.Store(fake.DeveloperBotID, sender, "before the restart")
	waitHandedOver(t, first)

	second := startWith(t, o, localExecutor(o, openChats(t, path)))
	second.router.ContinueAfter(1)
	second.router.StoreInThread(fake.DeveloperBotID, sender, "after the restart", root)
	waitHandedOver(t, second)

	sent := o.Sent()
	if len(sent) != 2 || sent[1].Chat != sent[0].LandedIn {
		t.Fatalf("sends = %+v, want the second in the first one's chat", sent)
	}
}

// Handing the starting message over again (its acknowledge was lost) repeats
// its `--chat new` send under the same request id, and Orca replays it.
func TestAResentStartingMessageIsReplayedNotDeliveredTwice(t *testing.T) {
	o := fake.NewOrca("")
	o.TimeoutAfterDelivery = 1
	setup := localExecutor(o, openChats(t, filepath.Join(t.TempDir(), threadchat.DefaultFileName)))
	setup.port.(*orca.OrcaCliAdapter).SendTimeout = 300 * time.Millisecond
	d := startWith(t, o, setup)
	d.router.Store(fake.DeveloperBotID, sender, "first")
	// The first send times out after Orca took it; the next notify resends.
	if !fake.WaitFor(10*time.Second, func() bool { return len(o.Attempts()) >= 1 }) {
		t.Fatal("no send")
	}
	d.router.Notify(fake.DeveloperBotID)
	waitHandedOver(t, d)

	if len(o.Sent()) != 1 || o.Replays() < 1 || o.ChatCount() != 1 {
		t.Fatalf("sent = %+v, replays = %d, chats = %d", o.Sent(), o.Replays(), o.ChatCount())
	}
	for _, a := range o.Attempts() {
		if a.Chat != "new" {
			t.Fatalf("every attempt for the starting message must be the same send: %+v", a)
		}
	}
}
