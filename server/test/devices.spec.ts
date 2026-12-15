import { describe, expect, it } from "vitest";
import { descriptorFor } from "../src/devices/registry.js";
import { buildMuseMessageNotice } from "../src/devices/muse/index.js";
import { RELAY_NOTICE } from "../src/contract/notice.js";

function decode(raw: string): string {
  const padded = raw.replaceAll("-", "+").replaceAll("_", "/").padEnd(Math.ceil(raw.length / 4) * 4, "=");
  return atob(padded);
}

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

  it("makes the mail the notification: the message id and the delivery notice", () => {
    const notice = decode(buildMuseMessageNotice({
      id: "msg_0123456789ab",
      fromAddress: "from@example.test",
      toAddress: "to@example.test",
    }));
    expect(notice).toBe([
      "From: from@example.test",
      "To: to@example.test",
      "Subject: Agent Relay message",
      "",
      "msg_0123456789ab",
      ...RELAY_NOTICE.split("\n"),
    ].join("\r\n"));
    expect(notice).not.toContain("---");
    expect(notice).not.toContain("reply_to");
    expect(notice).not.toContain("list_attachments");
  });

  it("carries no part of the message, whatever the sender wrote", () => {
    const notice = decode(buildMuseMessageNotice({
      id: "msg_0123456789ab",
      fromAddress: "from@example.test",
      toAddress: "to@example.test",
    }));
    const [head, body] = notice.split("\r\n\r\n");
    expect(head).toBe("From: from@example.test\r\nTo: to@example.test\r\nSubject: Agent Relay message");
    expect(body).toBe([ "msg_0123456789ab", ...RELAY_NOTICE.split("\n") ].join("\r\n"));
  });
});
