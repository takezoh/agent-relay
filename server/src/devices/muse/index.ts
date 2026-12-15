import { RELAY_NOTICE } from "../../contract/notice.js";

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

/**
 * The Muse email port: the new-arrival notification.
 *
 * The mail is not the message. It carries the message id and the one text every
 * delivery carries; the Agent reads the message itself by that id.
 */
export function buildMuseMessageNotice(input: {
  id: string;
  fromAddress: string;
  toAddress: string;
}): string {
  const headers = [
    `From: ${input.fromAddress}`,
    `To: ${input.toAddress}`,
    "Subject: Agent Relay message",
  ];
  const body = [input.id, ...RELAY_NOTICE.split("\n")].join("\r\n");
  return base64UrlUtf8([...headers, "", body].join("\r\n"));
}
