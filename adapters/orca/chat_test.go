package orca

import (
	"context"
	"testing"
)

const chatBot = "c915bfa1-c423-4deb-96f3-3552d45f0222"

func TestSendArgsNameTheChatAndAskForTheFullRecord(t *testing.T) {
	cli := newTestCLI(&fakeRunner{})
	const chat = "9ffa022f-ae45-4f46-ba27-dd3a479294a8"
	for _, tc := range []struct {
		chat string
		want []string
	}{
		{ChatNew, []string{"--chat", "new", "--full"}},
		{"9FFA022F-AE45-4F46-BA27-DD3A479294A8", []string{"--chat", chat, "--full"}},
	} {
		args, err := cli.SendArgs(SendRequest{BotUUID: chatBot, Subject: "s", Body: "b", Chat: tc.chat})
		if err != nil {
			t.Fatalf("SendArgs(%q): %v", tc.chat, err)
		}
		if !containsSeq(args, tc.want) {
			t.Fatalf("SendArgs(%q) = %q, want %q in it", tc.chat, args, tc.want)
		}
	}
	args, err := cli.SendArgs(SendRequest{BotUUID: chatBot, Subject: "s", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range args {
		if a == "--chat" || a == "--full" {
			t.Fatalf("no chat must leave the chat to Orca: %q", args)
		}
	}
	if _, err := cli.SendArgs(SendRequest{BotUUID: chatBot, Subject: "s", Body: "b", Chat: "--json"}); err == nil {
		t.Fatal("a chat that is neither new nor a UUID must be refused")
	}
}

// The full record (orcad 1.4.286: {message: {id, to_handle, ...}, next}) is the
// only answer that names the chat a new chat send landed in.
func TestSendReadsTheChatFromTheFullRecord(t *testing.T) {
	runner := &fakeRunner{result: jsonResult(`{"ok":true,"result":{"message":{"id":"msg_5e1","to_handle":"orca_session_id:9FFA022F-AE45-4F46-BA27-DD3A479294A8","type":"question"},"next":"Developer answers"}}`)}
	cli := newTestCLI(runner)
	cli.rememberHost(hostKey(chatBot), "")
	result, err := cli.SendDetailed(context.Background(), SendRequest{BotUUID: chatBot, Subject: "s", Body: "b", Chat: ChatNew})
	if err != nil {
		t.Fatalf("SendDetailed: %v", err)
	}
	if result.MessageID != "msg_5e1" || result.ChatID != "9ffa022f-ae45-4f46-ba27-dd3a479294a8" {
		t.Fatalf("result = %+v", result)
	}
}

func TestAHandleThatIsNotAChatNamesNoChat(t *testing.T) {
	for _, handle := range []string{"", "bot:Developer", "orca_session_id:not-a-uuid", "term_1234"} {
		if got := ChatOfHandle(handle); got != "" {
			t.Fatalf("ChatOfHandle(%q) = %q", handle, got)
		}
	}
}

func TestAGoneChatIsADefiniteRefusal(t *testing.T) {
	runner := &fakeRunner{result: Result{
		Stdout:   []byte(`{"ok":false,"error":{"code":"bot_chat_not_found","message":"Developer has no chat 9ffa022f-ae45-4f46-ba27-dd3a479294a8, so pick one that ` + "`orca bot chats`" + ` lists."}}`),
		ExitCode: 1,
	}}
	cli := newTestCLI(runner)
	cli.rememberHost(hostKey(chatBot), "")
	_, err := cli.SendDetailed(context.Background(), SendRequest{BotUUID: chatBot, Subject: "s", Body: "b", Chat: "9ffa022f-ae45-4f46-ba27-dd3a479294a8"})
	if !IsChatGone(err) {
		t.Fatalf("IsChatGone(%v) = false", err)
	}
	if IsChatGone(&SendError{Outcome: OutcomeUnknown, Code: ChatGoneCode}) {
		t.Fatal("an unknown outcome may have delivered, so it is not a gone chat")
	}
}
