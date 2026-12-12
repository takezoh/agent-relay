import { formatSender, type Sender } from "../../contract/agent.js";

export function museMail(env: RelayEnv) {
  const { MUSE_GMAIL_CLIENT_ID: clientId, MUSE_GMAIL_CLIENT_SECRET: clientSecret,
    MUSE_GMAIL_REFRESH_TOKEN: refreshToken } = env;
  if (!clientId || !clientSecret || !refreshToken) return null;

  return async (raw: string) => {
    const token = await fetch("https://oauth2.googleapis.com/token", {
      method: "POST",
      redirect: "manual",
      body: new URLSearchParams({
        grant_type: "refresh_token", client_id: clientId, client_secret: clientSecret, refresh_token: refreshToken,
      }),
    });
    if (!token.ok) throw new Error("Muse Gmail token refresh failed");
    const { access_token } = await token.json<{ access_token?: string }>();
    if (!access_token) throw new Error("Missing Muse Gmail access token");

    const sent = await fetch("https://gmail.googleapis.com/gmail/v1/users/me/messages/send", {
      method: "POST",
      redirect: "manual",
      headers: { authorization: `Bearer ${access_token}`, "content-type": "application/json" },
      body: JSON.stringify({ raw }),
    });
    if (!sent.ok) throw new Error("Muse Gmail send failed");
  };
}

function base64UrlUtf8(text: string): string {
  const bytes = new TextEncoder().encode(text);
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

/** One attachment reference as list_messages returns it. */
export interface MuseAttachmentRef {
  transfer_id: string;
  name: string;
  mime: string;
  size: number;
  state: string;
}

/**
 * The Muse email port. The message is the email: the body is the mail body, and
 * the relay calls it takes follow it — how to reply (a message an Agent sent) and
 * the attachments by message id (when there are any).
 */
export function buildMuseMessageNotice(input: {
  id: string;
  from: Sender;
  to: string;
  body: string;
  fromAddress: string;
  toAddress: string;
  attachments?: readonly MuseAttachmentRef[];
}): string {
  const headers = [
    `From: ${input.fromAddress}`,
    `To: ${input.toAddress}`,
    "Subject: Agent Relay message",
  ];
  // The body carries only the message. At its end, the relay calls it takes: the
  // reply (an Agent's message: a device cannot receive one), then the attachments
  // by message id when there are any.
  const calls = [
    ...(input.from.kind === "agent"
      ? [`To reply, call send_message addressed to ${formatSender(input.from)} with reply_to ${input.id}.`]
      : []),
    ...(input.attachments?.length
      ? [`This message has attachments; call list_attachments with message_id ${input.id}.`]
      : []),
  ];
  const body = [input.body, ...(calls.length ? ["", ...calls] : [])].join("\r\n");

  return base64UrlUtf8([...headers, "", body].join("\r\n"));
}
