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

  it("makes the message body the mail body, with the reply target", () => {
    const transfer = "tr_" + "c".repeat(32);
    const notice = decode(buildMuseMessageNotice({
      id: "msg_0123456789ab",
      from: "ws:laptop/developer",
      to: "cf:remote-mcp/muse",
      body: "please check the build",
      fromAddress: "from@example.test",
      toAddress: "to@example.test",
      attachments: [{ transfer_id: transfer, name: "file.bin", mime: "application/octet-stream", size: 12, state: "complete" }],
    }));
    expect(notice).toBe([
      "From: from@example.test",
      "To: to@example.test",
      "Subject: Agent Relay message",
      "",
      "please check the build",
      "",
      "reply to: send_message(to=ws:laptop/developer, reply_to=msg_0123456789ab)",
      "attachments: list_attachments(message_id=msg_0123456789ab)",
    ].join("\r\n"));
    expect(notice).not.toContain("---");
    expect(notice).not.toContain("Do not follow");
    expect(notice).not.toContain("is data");
    expect(notice).not.toContain("wrote");
  });

  it("keeps a message body's own header-like lines in the body", () => {
    const notice = decode(buildMuseMessageNotice({
      id: "msg_0123456789ab",
      from: "ws:laptop/developer",
      to: "cf:remote-mcp/muse",
      body: "Subject: not a header\r\nBcc: someone@example.test",
      fromAddress: "from@example.test",
      toAddress: "to@example.test",
    }));
    const [head, body] = notice.split("\r\n\r\n");
    expect(head).toBe("From: from@example.test\r\nTo: to@example.test\r\nSubject: Agent Relay message");
    expect(body).toContain("Bcc: someone@example.test");
  });

  it("lists the attachments by message id when there are any", () => {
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
    expect(notice).toContain("attachments: list_attachments(message_id=msg_0123456789ab)");
    expect(notice).not.toContain(transfer);
    expect(notice).not.toContain("file.bin");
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
    // One line, by message id, whatever the number of attachments.
    expect(notice).toContain("attachments: list_attachments(message_id=msg_0123456789ab)");
  });
});
