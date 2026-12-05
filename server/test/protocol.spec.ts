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

import versionRaw from "../../protocol/version?raw";
import ackDaemon from "../../protocol/fixtures/daemon-ack-daemon.json";
import ackOrca from "../../protocol/fixtures/daemon-ack-orca.json";
import hello from "../../protocol/fixtures/daemon-hello.json";
import nack from "../../protocol/fixtures/daemon-nack.json";
import ping from "../../protocol/fixtures/daemon-ping.json";
import reply from "../../protocol/fixtures/daemon-reply.json";
import { parseDaemonFrame } from "../src/protocol.js";

const PROTOCOL_VERSION = Number(versionRaw.trim());

/** Every daemon -> router fixture; the list is explicit so a new file is added here too. */
const DAEMON_FIXTURES: Array<{ name: string; frame: unknown }> = [
  { name: "daemon-hello.json", frame: hello },
  { name: "daemon-ack-daemon.json", frame: ackDaemon },
  { name: "daemon-ack-orca.json", frame: ackOrca },
  { name: "daemon-nack.json", frame: nack },
  { name: "daemon-reply.json", frame: reply },
  { name: "daemon-ping.json", frame: ping },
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
    expect(frame.protocol).toBe(PROTOCOL_VERSION);
    expect(frame.device).toMatchObject({ name: "studio-mac", platform: "darwin/arm64" });
    expect(frame.bots).toHaveLength(1);
    expect(frame.bots[0]).toMatchObject({ name: "Developer", specialty: "coding" });
    expect(frame.skipped_bots).toBe(0);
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
    expect(failure).toMatchObject({ type: "nack", message_id: "msg_0123456789ab" });

    const answer = parse(reply);
    expect(answer).toMatchObject({
      type: "reply",
      request_id: "msg_0123456789ab",
      orca_message_id: "msg_5d74b9d681cb",
      body: "LGTM",
      from_handle: "orca_session_id:aaa",
    });
  });

  it("accepts the JSON ping the daemon does not currently send", () => {
    expect(parse(ping)).toEqual({ type: "ping" });
  });
});
