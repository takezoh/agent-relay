import { describe, expect, it } from "vitest";
import { descriptorFor } from "../src/devices/registry.js";
import { buildMuseMessageNotice } from "../src/devices/muse/index.js";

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

  it("names a message's attachments for transfer_status instead of get_message", () => {
    const transfer = "tr_" + "a".repeat(32);
    const notice = decode(buildMuseMessageNotice({
      id: "msg_0123456789ab",
      from: "ws:laptop/developer",
      to: "cf:remote-mcp/muse",
      body: "body",
      fromAddress: "from@example.test",
      toAddress: "to@example.test",
      attachments: [{ transfer_id: transfer, name: "file.bin", mime: "application/octet-stream", size: 12, state: "complete" }],
    }));
    expect(notice).toContain(transfer);
    expect(notice).toContain('"file.bin"');
    expect(notice).toContain("transfer_status");
    expect(notice).toContain("[in Relay: transfer_status]");
    expect(notice).not.toContain("get_message");
  });

  it("attaches a fetched file to the Muse email", () => {
    const transfer = "tr_" + "b".repeat(32);
    const notice = decode(buildMuseMessageNotice({
      id: "msg_0123456789ab",
      from: "ws:laptop/developer",
      to: "cf:remote-mcp/muse",
      body: "body",
      fromAddress: "from@example.test",
      toAddress: "to@example.test",
      attachments: [{ transfer_id: transfer, name: "file.bin", mime: "application/octet-stream", size: 3, state: "complete" }],
      files: [{ transfer_id: transfer, name: "file.bin", mime: "application/octet-stream", data: new TextEncoder().encode("abc") }],
    }));
    expect(notice).toContain("multipart/mixed");
    expect(notice).toContain('filename="file.bin"');
    expect(notice).toContain("Content-Transfer-Encoding: base64");
    expect(notice).toContain("YWJj");
    expect(notice).toContain("[in this email]");
  });
});
