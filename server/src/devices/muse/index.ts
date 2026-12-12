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

function base64Bytes(bytes: Uint8Array): string {
  let binary = "";
  for (let i = 0; i < bytes.length; i += 0x8000) {
    binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  }
  return btoa(binary);
}

/** One attachment reference as list_messages returns it. */
export interface MuseAttachmentRef {
  transfer_id: string;
  name: string;
  mime: string;
  size: number;
  state: string;
}

/** An attachment the device fetched from Relay and puts in the email. */
export interface MuseAttachmentFile {
  transfer_id: string;
  name: string;
  mime: string;
  data: Uint8Array;
}

function headerSafe(value: string): string {
  return value.replace(/[\r\n\"]/g, "_").slice(0, 200) || "attachment";
}

function mimeSafe(value: string): string {
  return /^[\w.+-]+\/[\w.+-]+$/.test(value) ? value : "application/octet-stream";
}

/**
 * The Muse email port. The message is the email: the body is the mail body, and
 * two lines in call form follow it — the reply, and the attachments by message
 * id when there are any. Small attachments are fetched by the device and
 * attached as well.
 */
export function buildMuseMessageNotice(input: {
  id: string;
  from: string;
  to: string;
  body: string;
  fromAddress: string;
  toAddress: string;
  attachments?: readonly MuseAttachmentRef[];
  files?: readonly MuseAttachmentFile[];
}): string {
  const included = new Set((input.files ?? []).map((file) => file.transfer_id));
  const headers = [
    `From: ${input.fromAddress}`,
    `To: ${input.toAddress}`,
    "Subject: Agent Relay message",
  ];
  // The body carries only the message. At its end, the relay calls it takes:
  // the reply, then the attachments by message id when there are any.
  const body = [
    input.body,
    "",
    `reply to: send_message(to=${input.from}, reply_to=${input.id})`,
    ...(input.attachments?.length
      ? [`attachments: list_attachments(message_id=${input.id})`]
      : []),
  ].join("\r\n");

  const files = input.files ?? [];
  if (!files.length) return base64UrlUtf8([...headers, "", body].join("\r\n"));

  const mimeBoundary = `relay-mime-${crypto.randomUUID()}`;
  const mime = [
    ...headers,
    "MIME-Version: 1.0",
    `Content-Type: multipart/mixed; boundary="${mimeBoundary}"`,
    "",
    `--${mimeBoundary}`,
    "Content-Type: text/plain; charset=UTF-8",
    "Content-Transfer-Encoding: 8bit",
    "",
    body,
    ...files.flatMap((file) => {
      const name = headerSafe(file.name);
      const mimeType = mimeSafe(file.mime);
      return [
        `--${mimeBoundary}`,
        `Content-Type: ${mimeType}; name="${name}"`,
        "Content-Transfer-Encoding: base64",
        `Content-Disposition: attachment; filename="${name}"`,
        "",
        base64Bytes(file.data),
      ];
    }),
    `--${mimeBoundary}--`,
    "",
  ].join("\r\n");
  return base64UrlUtf8(mime);
}
