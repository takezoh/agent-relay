export const MUSE_SCHEMA = `CREATE TABLE IF NOT EXISTS muse_hints (
  message_id TEXT PRIMARY KEY, occurred TEXT NOT NULL
)`;

export function museMail(env: RelayEnv) {
  const { MUSE_EMAIL: port, MUSE_EMAIL_FROM: from, MUSE_EMAIL_TO: to } = env;
  if (!port || !from || !to) return null;
  return () => port.send({
    from,
    to,
    subject: "Agent Relay has unread mail",
    text: "Muse has unread messages. Open Muse to read your relay inbox.",
  });
}
