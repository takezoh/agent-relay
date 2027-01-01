/**
 * The router's pure core: addresses, reachability, messages, retention, the
 * call rules and the notify decisions. No Durable Object is involved.
 *
 * The 7-day boundary cases are design v6 §1.10: every period is inclusive
 * ("exactly N is still inside"), so the retention period and the Remote MCP
 * idle period can be equal without an unread message disappearing while its
 * recipient is still declared.
 */

import { describe, expect, it } from "vitest";

import { readSettings, settingsProblems } from "../src/shared/settings.js";
import { formatAgentRef, parseAgentRef, type Sender } from "../src/contract/agent.js";
import {
  clampObservedAt,
  presence,
  reachableUntil,
  snapshotStaleness,
  unreachableDeviceIds,
} from "../src/router/domain/directory.js";
import {
  createMessage,
  decideIdempotency,
  decodeCursor,
  encodeCursor,
  isRetained,
  newMessageId,
  publicMessage,
  retentionCutoff,
  validateSendInput,
  type MessageRecord,
} from "../src/router/domain/messaging.js";
import { resyncTargets, notifyOnStore } from "../src/router/domain/notify.js";
import {
  canRead,
  checkAcknowledge,
  checkCaller,
  checkReplyTo,
  resolveTo,
  visibleMessage,
} from "../src/router/domain/policy.js";

const SEVEN_DAYS = 7 * 24 * 60 * 60;
const T0 = "2026-12-01T00:00:00.000Z";
const at = (ms: number): string => new Date(Date.parse(T0) + ms).toISOString();

describe("agent addresses", () => {
  it("splits at the last slash so a device id may contain one", () => {
    expect(parseAgentRef("ws:abc:host/c915bfa1-c423-4deb-96f3-3552d45f0222")).toEqual({
      device_id: "ws:abc:host",
      agent_id: "c915bfa1-c423-4deb-96f3-3552d45f0222",
    });
    expect(parseAgentRef("cf:remote-mcp/muse")).toEqual({ device_id: "cf:remote-mcp", agent_id: "muse" });
    expect(parseAgentRef("mcp:a/b@example.com/main")).toEqual({
      device_id: "mcp:a/b@example.com",
      agent_id: "main",
    });
    expect(formatAgentRef({ device_id: "cf:remote-mcp", agent_id: "muse" })).toBe("cf:remote-mcp/muse");
  });

  it("refuses strings that are not an address", () => {
    for (const bad of ["", "muse", "/muse", "cf:remote-mcp/", "cf:remote mcp/muse", 42, null]) {
      expect(parseAgentRef(bad)).toBeNull();
    }
  });
});

describe("presence (one grace for every device)", () => {
  const facts = { lastSeen: T0, graceSeconds: 600 };

  it("keeps a device that lost its socket away until the grace, inclusive, and gone one millisecond later", () => {
    expect(presence({ ...facts, socket: false, routed: false, now: at(600_000) })).toBe("away");
    expect(presence({ ...facts, socket: false, routed: false, now: at(600_001) })).toBe("gone");
  });

  it("is connected while a socket is open, however long ago the device was seen", () => {
    expect(presence({ ...facts, socket: true, routed: false, now: at(10 * 600_000) })).toBe("connected");
    expect(reachableUntil({ ...facts, socket: true })).toBeNull();
    expect(reachableUntil({ ...facts, socket: false })).toBe(at(600_000));
  });

  it("calls a routed device connected while it checks in, and gone once it stops for longer than the grace", () => {
    expect(presence({ ...facts, socket: false, routed: true, now: at(0) })).toBe("connected");
    expect(presence({ ...facts, socket: false, routed: true, now: at(600_000) })).toBe("connected");
    expect(presence({ ...facts, socket: false, routed: true, now: at(600_001) })).toBe("gone");
    expect(presence({ lastSeen: "not a time", graceSeconds: 600, socket: false, routed: true, now: T0 })).toBe("gone");
  });

  it("sweeps only devices that are disconnected and past the grace", () => {
    const devices = [
      { kind: "agent", device_id: "a", last_seen: at(0) },
      { kind: "agent", device_id: "b", last_seen: at(0) },
      { kind: "agent", device_id: "c", last_seen: at(500_000) },
    ];
    expect(unreachableDeviceIds(devices, (id) => id === "b", at(700_000), 600)).toEqual(["a"]);
  });

  it("reports staleness reasons independently of the connection", () => {
    expect(
      snapshotStaleness({ observedAt: null, connected: true, now: T0, staleSeconds: 900, lastRefreshError: null }),
    ).toEqual({ stale: true, reasons: ["never_observed"] });
    expect(
      snapshotStaleness({ observedAt: T0, connected: false, now: at(1000), staleSeconds: 900, lastRefreshError: "x" }),
    ).toEqual({ stale: true, reasons: ["offline", "refresh_failed"] });
    expect(clampObservedAt(at(5000), T0)).toBe(T0);
  });
});

describe("send validation", () => {
  it("needs an address and a body, and carries no kind", () => {
    const plain = validateSendInput({ to: "cf:remote-mcp/muse", body: "hi" });
    expect(plain.ok).toBe(true);
    expect(plain.ok && "kind" in plain.value).toBe(false);
    expect(plain.ok && plain.value.reply_to).toBeUndefined();
    const reply = validateSendInput({ to: "cf:remote-mcp/muse", body: "hi", reply_to: "msg_0123456789ab" });
    expect(reply.ok && reply.value.reply_to).toBe("msg_0123456789ab");
  });

  it("refuses bad arguments with stable codes", () => {
    const code = (args: Record<string, unknown>) => {
      const result = validateSendInput(args);
      return result.ok ? "ok" : result.code;
    };
    expect(code({ body: "x" })).toBe("invalid_to");
    expect(code({ to: "cf:remote-mcp/muse", body: " " })).toBe("empty_body");
    expect(code({ to: "cf:remote-mcp/muse", body: "x".repeat(64 * 1024 + 1) })).toBe("body_too_large");
    expect(code({ to: "cf:remote-mcp/muse", body: "x", reply_to: "nope" })).toBe("invalid_reply_to");
    expect(code({ to: "cf:remote-mcp/muse", body: "x", idempotency_key: "" })).toBe("invalid_idempotency_key");
  });
});

function message(overrides: Partial<MessageRecord> = {}): MessageRecord {
  const send = validateSendInput({ to: "cf:remote-mcp/muse", body: "hello", idempotency_key: "k1" });
  if (!send.ok) throw new Error("fixture");
  return {
    ...createMessage({
      id: "msg_0123456789ab",
      from: { kind: "agent", device_id: "ws:laptop", agent_id: "bot-a" },
      send: send.value,
      now: T0,
    }),
    ...overrides,
  };
}

describe("retention (7 days, inclusive)", () => {
  it("keeps a message exactly 7 days old and drops it one millisecond later", () => {
    expect(isRetained(T0, at(SEVEN_DAYS * 1000), SEVEN_DAYS)).toBe(true);
    expect(isRetained(T0, at(SEVEN_DAYS * 1000 + 1), SEVEN_DAYS)).toBe(false);
  });

  it("agrees with the SQL cutoff at and around the boundary", () => {
    for (const offset of [-1, 0, 1]) {
      const now = at(SEVEN_DAYS * 1000 + offset);
      const cutoff = retentionCutoff(now, SEVEN_DAYS);
      expect(T0 >= cutoff).toBe(isRetained(T0, now, SEVEN_DAYS));
    }
  });

  it("lets a message stored in the same millisecond as a read be read exactly 7 days later", () => {
    // The previous read and the new message share T0 (timestamps can collide);
    // the next read comes exactly one retention period later.
    const record = message({ created_at: T0 });
    const caller: Sender = { kind: "agent", device_id: "cf:remote-mcp", agent_id: "muse" };
    const found = visibleMessage(record, caller, at(SEVEN_DAYS * 1000), SEVEN_DAYS);
    expect(found.ok).toBe(true);
  });

  it("treats an expired parent as unknown for reply_to and as not found for reads", () => {
    const record = message();
    const late = at(SEVEN_DAYS * 1000 + 1);
    expect(checkReplyTo(record, late, SEVEN_DAYS)).toMatchObject({ ok: false, code: "unknown_reply_to" });
    expect(checkReplyTo(record, at(SEVEN_DAYS * 1000), SEVEN_DAYS).ok).toBe(true);
    expect(
      visibleMessage(record, { kind: "agent", device_id: "cf:remote-mcp", agent_id: "muse" }, late, SEVEN_DAYS),
    ).toMatchObject({ ok: false, code: "message_not_found" });
  });
});

describe("idempotency", () => {
  it("replays the same content and refuses different content for the same key", () => {
    const existing = message();
    const same = validateSendInput({ to: "cf:remote-mcp/muse", body: "hello", idempotency_key: "k1" });
    const other = validateSendInput({ to: "cf:remote-mcp/muse", body: "changed", idempotency_key: "k1" });
    if (!same.ok || !other.ok) throw new Error("fixture");
    expect(decideIdempotency(existing, same.value)).toBe("replay");
    expect(decideIdempotency(existing, other.value)).toBe("conflict");
    expect(decideIdempotency(null, other.value)).toBe("create");
  });
});

describe("cursors and views", () => {
  it("round-trips a seq and refuses anything else", () => {
    const encoded = encodeCursor(42);
    expect(decodeCursor(encoded)).toEqual({ ok: true, seq: 42 });
    expect(decodeCursor("not a cursor!").ok).toBe(false);
    expect(decodeCursor(encodeCursor(0)).ok).toBe(false);
  });

  it("prints a tagged sender, the recipient address and one state", () => {
    const view = publicMessage(message());
    expect(view).toMatchObject({
      from: { kind: "agent", device_id: "ws:laptop", agent_id: "bot-a" },
      to: "cf:remote-mcp/muse",
      state: "delivered",
      thread_id: "msg_0123456789ab",
    });
    // `state` is the only read signal: there is no `read` flag beside it.
    expect(view).not.toHaveProperty("read");
    expect(view).not.toHaveProperty("kind");
    expect(publicMessage(message({ read: true })).state).toBe("read");
    expect(newMessageId()).toMatch(/^msg_[0-9a-f]{12}$/);
  });

  it("keeps a device sender apart from any Agent address", () => {
    const record = message({ from: { kind: "device", device_id: "ws:laptop" } });
    expect(publicMessage(record).from).toEqual({ kind: "device", device_id: "ws:laptop" });
    // The sender can never be a recipient, and its message is not replyable.
    expect(checkReplyTo(record, T0, SEVEN_DAYS)).toMatchObject({ ok: false, code: "message_not_replyable" });
    expect(canRead(record, { kind: "device", device_id: "ws:laptop" })).toBe(true);
    expect(canRead(record, { kind: "agent", device_id: "ws:laptop", agent_id: "bot-a" })).toBe(false);
  });
});

describe("call rules", () => {
  it("requires the caller to be declared by its own device", () => {
    expect(checkCaller(["a", "b"], "b").ok).toBe(true);
    expect(checkCaller(["a"], "b")).toMatchObject({ ok: false, code: "unknown_agent" });
  });

  it("refuses an unreachable device before an undeclared agent", () => {
    const to = { kind: "agent", device_id: "ws:laptop", agent_id: "bot-a" };
    expect(resolveTo(to, { deviceReachable: false, declaredAgentIds: ["bot-a"] })).toMatchObject({
      code: "device_unreachable",
    });
    expect(resolveTo(to, { deviceReachable: true, declaredAgentIds: [] })).toMatchObject({
      code: "unknown_agent",
    });
    expect(resolveTo(to, { deviceReachable: true, declaredAgentIds: ["bot-a"] }).ok).toBe(true);
  });

  it("lets only the recipient acknowledge and hides messages from third parties", () => {
    const record = message();
    const sender: Sender = { kind: "agent", device_id: "ws:laptop", agent_id: "bot-a" };
    const recipient: Sender = { kind: "agent", device_id: "cf:remote-mcp", agent_id: "muse" };
    expect(checkAcknowledge(record, recipient).ok).toBe(true);
    expect(checkAcknowledge(record, sender)).toMatchObject({ code: "message_not_acknowledgeable" });
    expect(visibleMessage(record, { kind: "agent", device_id: "ws:other", agent_id: "x" }, T0, SEVEN_DAYS)).toMatchObject({
      code: "message_not_found",
    });
  });
});

describe("notify decisions", () => {
  it("notifies a stored message only when the recipient can hear it", () => {
    expect(notifyOnStore({ recipientConnected: true, recipientDeclared: true })).toBe(true);
    expect(notifyOnStore({ recipientConnected: false, recipientDeclared: true })).toBe(false);
    expect(notifyOnStore({ recipientConnected: true, recipientDeclared: false })).toBe(false);
  });

  it("resyncs every declared agent with unread mail, in declaration order", () => {
    expect(resyncTargets(["a", "b", "c"], ["c", "x", "a"])).toEqual(["a", "c"]);
  });
});

describe("settings", () => {
  it("defaults to a 7-day retention equal to the 7-day MCP idle period", () => {
    const settings = readSettings({});
    expect(settings.retentionSeconds).toBe(SEVEN_DAYS);
    expect(settings.mcpAgentIdleSeconds).toBe(SEVEN_DAYS);
    expect(settings.deviceGraceSeconds).toBe(600);
    expect(settingsProblems(settings)).toEqual([]);
  });

  it("refuses a retention shorter than the MCP idle period", () => {
    const settings = readSettings({ RELAY_MESSAGE_RETENTION_SECONDS: String(SEVEN_DAYS - 1) });
    expect(settingsProblems(settings)).toHaveLength(1);
  });

  it("refuses a keepalive that is not below the grace", () => {
    const settings = readSettings({ RELAY_MCP_KEEPALIVE_SECONDS: "600" });
    expect(settingsProblems(settings)).toHaveLength(1);
  });

  it("refuses a grace of 0, which no device without a socket could check in within", () => {
    expect(settingsProblems(readSettings({ RELAY_DEVICE_GRACE_SECONDS: "0" }))).toHaveLength(1);
  });
});
