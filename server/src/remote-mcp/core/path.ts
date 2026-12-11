/**
 * Which Agent an MCP request is for. Pure.
 *
 * The Remote MCP device tells its Agents apart by the URL path: an MCP client
 * is registered with `https://<host>/mcp/<agent_id>`.
 * The path is a label, not a credential: Cloudflare Access decides who may call
 * at all, and only the owner can. Query strings are not used, because the MCP
 * authorization's resource indicator (RFC 8707) should not carry one.
 */

/** Lower-case letters, digits, '_' and '-', starting with a letter or digit; 1-63. */
export const MCP_AGENT_ID_PATTERN = /^[a-z0-9][a-z0-9_-]{0,62}$/;

export function isMcpAgentId(value: unknown): value is string {
  return typeof value === "string" && MCP_AGENT_ID_PATTERN.test(value);
}

export type AgentPath =
  | { ok: true; agentId: string }
  | { ok: false; status: number; code: string; message: string };

/** Resolve a normalised path below `/mcp`. `/mcp` alone names no Agent. */
export function resolveAgentPath(path: string): AgentPath {
  if (path === "/mcp") {
    return {
      ok: false,
      status: 404,
      code: "agent_required",
      message: "Use /mcp/<agent_id>: the path names the Agent this MCP client is.",
    };
  }
  const agentId = path.startsWith("/mcp/") ? path.slice("/mcp/".length) : "";
  // Muse's dedicated URL owns this existing Agent address.
  if (agentId === "muse") {
    return { ok: false, status: 404, code: "not_found", message: "No route for this path." };
  }
  if (!isMcpAgentId(agentId)) {
    return {
      ok: false,
      status: 404,
      code: "invalid_agent_path",
      message: "The agent id in /mcp/<agent_id> must be 1-63 lower-case letters, digits, '_' or '-'.",
    };
  }
  return { ok: true, agentId };
}
