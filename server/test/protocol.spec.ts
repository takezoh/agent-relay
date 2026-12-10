/**
 * Contract tests against the shared fixtures in `protocol/fixtures`.
 *
 * The Go daemon is tested against the JSON Schema in `protocol/schema`
 * (daemon/internal/wire/schema_test.go); this file feeds the same fixtures to
 * the parser the Durable Object uses, so a field the daemon sends and this
 * parser does not expect (or the other way round) fails here instead of on a
 * live socket. The ack `stage` is the case that made this necessary: the
 * daemon used to send acks without it and every one was dropped as bad_frame.
 */

import { describe, expect, it } from "vitest";

import versionRaw from "../../protocol/v1/version?raw";
import ackDaemon from "../../protocol/v1/fixtures/daemon-ack-daemon.json";
import ackOrca from "../../protocol/v1/fixtures/daemon-ack-orca.json";
import hello from "../../protocol/v1/fixtures/daemon-hello.json";
import nack from "../../protocol/v1/fixtures/daemon-nack.json";
import nackUnknown from "../../protocol/v1/fixtures/daemon-nack-unknown.json";
import ping from "../../protocol/v1/fixtures/daemon-ping.json";
import reply from "../../protocol/v1/fixtures/daemon-reply.json";
import replyProgress from "../../protocol/v1/fixtures/daemon-reply-progress.json";
import botsRefreshFailed from "../../protocol/v1/fixtures/daemon-bots_refresh_failed.json";
import botsSnapshot from "../../protocol/v1/fixtures/daemon-bots_snapshot.json";
import dispatchFixture from "../../protocol/v1/fixtures/worker-dispatch.json";
import botsRefreshFixture from "../../protocol/v1/fixtures/worker-bots_refresh.json";
import {
  IllegalAckError,
  applyAck,
  createMessageRecord,
  enqueue,
  markDispatching,
} from "../src/core/messages.js";
import {
  PROTOCOL_VERSION,
  buildDispatchFrame,
  encodeFrame,
  parseDaemonFrame,
} from "../src/protocol.js";

const PROTOCOL_VERSION_FROM_FILE = Number(versionRaw.trim());

/** Every daemon -> router fixture; the list is explicit so a new file is added here too. */
const DAEMON_FIXTURES: Array<{ name: string; frame: unknown }> = [
  { name: "daemon-hello.json", frame: hello },
  { name: "daemon-ack-daemon.json", frame: ackDaemon },
  { name: "daemon-ack-orca.json", frame: ackOrca },
  { name: "daemon-nack.json", frame: nack },
  { name: "daemon-nack-unknown.json", frame: nackUnknown },
  { name: "daemon-reply.json", frame: reply },
  { name: "daemon-reply-progress.json", frame: replyProgress },
  { name: "daemon-ping.json", frame: ping },
  { name: "daemon-bots_snapshot.json", frame: botsSnapshot },
  { name: "daemon-bots_refresh_failed.json", frame: botsRefreshFailed },
];

function parse(fixture: unknown) {
  const result = parseDaemonFrame(JSON.stringify(fixture));
  if (!result.ok) {
    throw new Error(`fixture was rejected: ${result.code}: ${result.message}`);
  }
  return result.frame;
}

describe("daemon frames from protocol/fixtures", () => {
  it("parses every fixture without bad_frame", () => {
    for (const fixture of DAEMON_FIXTURES) {
      const result = parseDaemonFrame(JSON.stringify(fixture.frame));
      expect(result, fixture.name).toMatchObject({ ok: true });
    }
  });

  it("reads the hello snapshot and the shared protocol version", () => {
    const frame = parse(hello);
    expect(frame.type).toBe("hello");
    if (frame.type !== "hello") throw new Error("not a hello");
    expect(frame.protocol).toBe(PROTOCOL_VERSION_FROM_FILE);
    // The daemon's claim of when it read the bot list travels with the snapshot.
    expect(frame.observed_at).toBe("2026-12-06T11:59:58Z");
    expect(frame.device).toMatchObject({ name: "studio-mac", platform: "darwin/arm64" });
    expect(frame.bots).toHaveLength(1);
    expect(frame.bots[0]).toMatchObject({ name: "Developer", specialty: "coding" });
    expect(frame.skipped_bots).toBe(0);
  });

  it("rejects a hello whose observed_at is not a time", () => {
    const result = parseDaemonFrame(
      JSON.stringify({
        type: "hello",
        protocol: 1,
        observed_at: "yesterday",
        device: {},
        bots: [],
      }),
    );
    expect(result).toMatchObject({ ok: false, code: "bad_frame" });
  });

  it("accepts a hello that claims no observation", () => {
    // A daemon that could not read `orca bot list` sends no observed_at; the
    // router then keeps the snapshot it already has (discovery.spec.ts).
    const frame = parse({ type: "hello", protocol: 1, device: {}, bots: [] });
    expect(frame.type).toBe("hello");
    if (frame.type !== "hello") throw new Error("not a hello");
    expect(frame.observed_at).toBeUndefined();
  });

  it("distinguishes the two ack stages", () => {
    const receipt = parse(ackDaemon);
    expect(receipt).toEqual({
      type: "ack",
      stage: "daemon",
      message_id: "msg_0123456789ab",
    });

    const accepted = parse(ackOrca);
    expect(accepted).toEqual({
      type: "ack",
      stage: "orca",
      message_id: "msg_0123456789ab",
      orca_message_id: "msg_0219ae473770",
    });
  });

  it("still rejects an ack without a stage (C-1)", () => {
    const legacy = { type: "ack", message_id: "msg_0123456789ab", orca_message_id: "msg_0219ae473770" };
    const result = parseDaemonFrame(JSON.stringify(legacy));
    expect(result).toMatchObject({ ok: false, code: "bad_frame" });
  });

  it("reads a nack and a reply", () => {
    const failure = parse(nack);
    expect(failure).toMatchObject({
      type: "nack",
      message_id: "msg_0123456789ab",
      code: "cli_timeout",
    });
    // The code is the classification, the reason is only for humans (C-7).
    expect(parse(nackUnknown)).toMatchObject({ type: "nack", code: "unknown_outcome" });

    const answer = parse(reply);
    expect(answer).toMatchObject({
      type: "reply",
      request_id: "msg_0123456789ab",
      orca_message_id: "msg_5d74b9d681cb",
      kind: "reply",
      body: "LGTM",
      from_handle: "orca_session_id:aaa",
    });
    // A second answer to the same request is another frame with the same
    // request_id and another kind; the router keeps both (Step 8 batch 2b).
    expect(parse(replyProgress)).toMatchObject({
      type: "reply",
      request_id: "msg_0123456789ab",
      kind: "progress",
      body: "running the migration now",
    });
    // An absent kind is an answer; a label neither side knows is refused.
    const unlabelled = { ...(reply as Record<string, unknown>) };
    delete unlabelled.kind;
    expect(parse(unlabelled)).toMatchObject({ type: "reply", kind: "reply" });
    expect(
      parseDaemonFrame(JSON.stringify({ ...(reply as Record<string, unknown>), kind: "shrug" })),
    ).toMatchObject({ ok: false, code: "bad_frame" });
  });

  it("rejects a nack without a code", () => {
    const result = parseDaemonFrame(
      JSON.stringify({ type: "nack", message_id: "msg_0123456789ab", reason: "no code" }),
    );
    expect(result).toMatchObject({ ok: false, code: "bad_frame" });
  });

  it("accepts the JSON ping the daemon does not currently send", () => {
    expect(parse(ping)).toEqual({ type: "ping" });
  });

  it("reads a refreshed inventory and a failed re-read (C-3)", () => {
    const snapshot = parse(botsSnapshot);
    expect(snapshot).toMatchObject({
      type: "bots_snapshot",
      observed_at: "2026-12-06T12:00:05Z",
      skipped_bots: 0,
    });
    if (snapshot.type !== "bots_snapshot") throw new Error("not a snapshot");
    expect(snapshot.bots.map((bot) => bot.name)).toEqual(["Developer", "Reviewer"]);

    expect(parse(botsRefreshFailed)).toEqual({
      type: "bots_refresh_failed",
      code: "cli_timeout",
      reason: "orca bot list timed out after 120s",
    });
  });

  it("rejects a snapshot without an observation time and a failure without a code", () => {
    const noTime = parseDaemonFrame(
      JSON.stringify({ type: "bots_snapshot", bots: [{ bot_id: "x", name: "Bot" }] }),
    );
    expect(noTime).toMatchObject({ ok: false, code: "bad_frame" });

    const noCode = parseDaemonFrame(
      JSON.stringify({ type: "bots_refresh_failed", reason: "broke" }),
    );
    expect(noCode).toMatchObject({ ok: false, code: "bad_frame" });
  });
});

describe("router frames from protocol/fixtures", () => {
  it("asks for a re-read with the frame the fixture shows (C-3)", () => {
    expect(JSON.parse(encodeFrame({ type: "bots_refresh" }))).toEqual(botsRefreshFixture);
  });

  it("emits the dispatch frame the fixture shows (C-8)", () => {
    const ttlSeconds = Math.round(
      (Date.parse(dispatchFixture.expires_at) - Date.parse(dispatchFixture.message.created_at)) / 1000,
    );
    const frame = buildDispatchFrame(
      {
        id: dispatchFixture.message.message_id,
        bot_id: dispatchFixture.message.bot_id,
        ...(dispatchFixture.message.bot_name ? { bot_name: dispatchFixture.message.bot_name } : {}),
        ...(dispatchFixture.message.subject ? { subject: dispatchFixture.message.subject } : {}),
        body: dispatchFixture.message.body,
        ...(dispatchFixture.message.reply_to ? { reply_to: dispatchFixture.message.reply_to } : {}),
        created_at: dispatchFixture.message.created_at,
      },
      dispatchFixture.attempt,
      ttlSeconds,
    );
    expect(frame).toEqual(dispatchFixture);
    expect(frame.type).toBe("dispatch");
    if (frame.type !== "dispatch") throw new Error("not a dispatch frame");
    expect(frame.protocol).toBe(PROTOCOL_VERSION);
    expect(PROTOCOL_VERSION).toBe(PROTOCOL_VERSION_FROM_FILE);
    expect(frame.expires_at).toBe("2026-12-07T12:00:00.000Z");
    expect(frame.attempt).toBe(1);
  });
});

describe("the two ack stages drive the router state", () => {
  const BOT = "c915bfa1-c423-4deb-96f3-3552d45f0222";
  const T0 = "2026-12-06T12:00:00.000Z";
  const T1 = "2026-12-06T12:00:01.000Z";
  const T2 = "2026-12-06T12:00:02.000Z";
  const T3 = "2026-12-06T12:00:03.000Z";

  function dispatching() {
    const accepted = createMessageRecord({
      id: "msg_0123456789ab",
      deviceId: "stub:test-client-id",
      input: { bot_id: BOT, body: "please review" },
      now: T0,
    });
    return markDispatching(enqueue(accepted, T1), T1);
  }

  function ackFrame(fixture: unknown) {
    const frame = parse(fixture);
    if (frame.type !== "ack") throw new Error("not an ack fixture");
    return frame;
  }

  it("moves dispatching -> delivered when daemon then orca arrive", () => {
    const receipt = ackFrame(ackDaemon);
    const afterDaemon = applyAck(dispatching(), { stage: receipt.stage, now: T2 });
    expect(afterDaemon.state).toBe("dispatching");
    expect(afterDaemon.acks).toEqual({ router_at: T0, daemon_at: T2 });
    expect(afterDaemon.orca_message_id).toBeUndefined();

    const accepted = ackFrame(ackOrca);
    if (accepted.stage !== "orca") throw new Error("expected the orca stage");
    const afterOrca = applyAck(afterDaemon, {
      stage: accepted.stage,
      now: T3,
      orca_message_id: accepted.orca_message_id,
    });
    expect(afterOrca.state).toBe("delivered");
    expect(afterOrca.orca_message_id).toBe("msg_0219ae473770");
    expect(afterOrca.acks).toEqual({ router_at: T0, daemon_at: T2, orca_at: T3 });
  });

  it("refuses the reverse order", () => {
    const accepted = ackFrame(ackOrca);
    if (accepted.stage !== "orca") throw new Error("expected the orca stage");
    const delivered = applyAck(dispatching(), {
      stage: accepted.stage,
      now: T2,
      orca_message_id: accepted.orca_message_id,
    });
    const receipt = ackFrame(ackDaemon);
    expect(() => applyAck(delivered, { stage: receipt.stage, now: T3 })).toThrow(IllegalAckError);
  });
});
