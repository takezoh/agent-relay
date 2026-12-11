/**
 * Contract tests against the shared fixtures in protocol/fixtures.
 *
 * The Go side validates the same fixtures against protocol/schema
 * (protocol/protocol_test.go, daemon/internal/wire). Here the fixtures go
 * through the parsers the Worker uses, so a field one side sends and the other
 * does not read fails a test instead of a live socket.
 */

import { describe, expect, it } from "vitest";

import versionRaw from "../../protocol/version?raw";
import toolsJson from "../../protocol/tools.json";
import agentCall from "../../protocol/fixtures/device-agent_call.json";
import agentCallList from "../../protocol/fixtures/device-agent_call-list_messages.json";
import refreshFailed from "../../protocol/fixtures/device-agents_refresh_failed.json";
import snapshot from "../../protocol/fixtures/device-agents_snapshot.json";
import hello from "../../protocol/fixtures/device-hello.json";
import ping from "../../protocol/fixtures/device-ping.json";
import agentResult from "../../protocol/fixtures/router-agent_result.json";
import agentResultError from "../../protocol/fixtures/router-agent_result-error.json";
import agentsRefresh from "../../protocol/fixtures/router-agents_refresh.json";
import routerError from "../../protocol/fixtures/router-error.json";
import notify from "../../protocol/fixtures/router-notify.json";
import pong from "../../protocol/fixtures/router-pong.json";
import welcome from "../../protocol/fixtures/router-welcome.json";
import {
  AGENT_OPS,
  PROTOCOL_VERSION,
  encodeFrame,
  parseDeviceFrame,
  parseRouterFrame,
} from "../src/contract/frames.js";

describe("protocol version", () => {
  it("matches protocol/version", () => {
    expect(PROTOCOL_VERSION).toBe(Number(versionRaw.trim()));
  });

  it("lists the tools of protocol/tools.json as the agent_call ops", () => {
    expect((toolsJson as { name: string }[]).map((tool) => tool.name)).toEqual([...AGENT_OPS]);
  });
});

describe("device frames from protocol/fixtures", () => {
  it("parses every device fixture and encodes it back unchanged", () => {
    for (const fixture of [hello, snapshot, refreshFailed, agentCall, agentCallList, ping]) {
      const parsed = parseDeviceFrame(JSON.stringify(fixture));
      expect(parsed.ok, JSON.stringify(parsed)).toBe(true);
      if (!parsed.ok) continue;
      expect(JSON.parse(encodeFrame(parsed.frame))).toEqual(fixture);
    }
  });

  it("refuses a malformed agent_call and an unknown op", () => {
    const bad = (frame: Record<string, unknown>) => parseDeviceFrame(JSON.stringify(frame));
    expect(bad({ ...agentCall, call_id: "has space" }).ok).toBe(false);
    expect(bad({ ...agentCall, op: "list_bots" }).ok).toBe(false);
    expect(bad({ ...agentCall, agent_id: "a/b" }).ok).toBe(false);
    expect(bad({ ...agentCall, args: [] }).ok).toBe(false);
    expect(bad({ type: "dispatch" })).toMatchObject({ ok: false, code: "unknown_frame" });
    expect(parseDeviceFrame("not json")).toMatchObject({ ok: false, code: "bad_frame" });
  });

  it("skips a bad agent row instead of dropping the list", () => {
    const parsed = parseDeviceFrame(
      JSON.stringify({
        ...snapshot,
        agents: [...snapshot.agents, { agent_id: "x/y", name: "bad" }, { name: "no id" }],
      }),
    );
    expect(parsed.ok && parsed.frame.type === "agents_snapshot" && parsed.frame.agents).toHaveLength(2);
    expect(parsed.ok && parsed.frame.type === "agents_snapshot" && parsed.frame.skipped_agents).toBe(2);
  });
});

describe("router frames from protocol/fixtures", () => {
  it("parses every router fixture and encodes it back unchanged", () => {
    for (const fixture of [welcome, notify, agentsRefresh, agentResult, agentResultError, pong, routerError]) {
      const parsed = parseRouterFrame(JSON.stringify(fixture));
      expect(parsed.ok, JSON.stringify(parsed)).toBe(true);
      if (!parsed.ok) continue;
      expect(JSON.parse(encodeFrame(parsed.frame))).toEqual(fixture);
    }
  });
});
