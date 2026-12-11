import { describe, expect, it } from "vitest";
import { replyKeyId, scopedReply } from "../src/devices/muse/reply.js";
import { descriptorFor } from "../src/devices/registry.js";

const request = { id: "msg_1", number: "0123456789abcdef" };
const sender = "pax@example.test";

function args(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    to: sender,
    reply_to: "msg_1",
    idempotency_key: "muse-reply-msg_1",
    kind: "reply",
    body: "0123456789abcdef: 3 unread",
    ...overrides,
  };
}

describe("the Muse reply scope (pure)", () => {
  it("accepts one exact count line in the original thread", () => {
    expect(scopedReply(args(), request, "msg_1", sender)).toEqual({ ok: true });
  });

  it("passes through a call that is not a Muse reply", () => {
    expect(scopedReply(args({ idempotency_key: "other" }), undefined, "", sender)).toEqual({ ok: true });
  });

  it("refuses a reply that does not match the request", () => {
    const cases: Record<string, unknown>[] = [
      { body: "0123456789abcdef: 3 unread\n" },
      { body: "0123456789abcdef: 03 unread" },
      { body: "other: 3 unread" },
      { to: "someone-else" },
      { reply_to: "msg_2" },
      { kind: "message" },
      { attachments: [] },
      { subject: "x" },
      { body: 3 },
    ];
    for (const override of cases) {
      expect(scopedReply(args(override), request, "msg_1", sender).ok).toBe(false);
    }
    // The caller derives the key from the argument; a different key is a different request.
    expect(scopedReply(args(), request, "msg_2", sender).ok).toBe(false);
  });

  it("refuses a reply-key call whose request record is missing", () => {
    expect(scopedReply(args(), undefined, "msg_1", sender).ok).toBe(false);
  });
});

describe("the device registry", () => {
  it("names each device and its Agent", () => {
    expect(descriptorFor("remote-mcp")).toMatchObject({ kind: "muse", agentId: "muse" });
    expect(descriptorFor("duet")).toMatchObject({ kind: "duet", agentId: "duet" });
    expect(descriptorFor("dots:abc")).toMatchObject({ kind: "dots", agentId: "dots" });
  });

  it("derives the Dots wire name from its owner", () => {
    expect(descriptorFor("dots:abc").name("abc")).toBe("dots:abc");
    expect(descriptorFor("remote-mcp").name("")).toBe("remote-mcp");
  });

  it("reads only the documented reply-key prefix", () => {
    expect(replyKeyId("muse-reply-msg_1")).toBe("msg_1");
    expect(replyKeyId("other-msg_1")).toBe("");
    expect(replyKeyId(undefined)).toBe("");
  });
});
