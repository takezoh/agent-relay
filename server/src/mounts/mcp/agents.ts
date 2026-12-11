/**
 * The Remote MCP device's Agents. Pure.
 *
 * An MCP client becomes an Agent the first time it calls `/<device>/mcp`;
 * there is no registration step. The device declares an Agent to the router
 * while its last call is at most the idle period old (7 days by default, the
 * Q4 rule carried over from the removed pull devices). A call after that
 * declares it again under the same id, and its unread mail is still there
 * (the retention period is at least the idle period; config.ts).
 *
 * The boundary is inclusive, like every period in the relay: an Agent whose
 * last call is exactly the idle period old is still declared.
 */

import type { AgentDecl } from "../../contract/frames.js";

export interface AgentEntry {
  agent_id: string;
  name: string;
  first_seen: string;
  last_call_at: string;
}

export function isDeclared(entry: AgentEntry, now: string, idleSeconds: number): boolean {
  const elapsedMs = Date.parse(now) - Date.parse(entry.last_call_at);
  if (Number.isNaN(elapsedMs)) return false;
  return elapsedMs <= idleSeconds * 1000;
}

/** The Agents to declare now, oldest first, as protocol agent entries. */
export function declaredAgents(entries: readonly AgentEntry[], now: string, idleSeconds: number): AgentDecl[] {
  return [...entries]
    .filter((entry) => isDeclared(entry, now, idleSeconds))
    .sort((a, b) => a.first_seen.localeCompare(b.first_seen) || a.agent_id.localeCompare(b.agent_id))
    .map((entry) => ({ agent_id: entry.agent_id, name: entry.name }));
}

/**
 * When the next declared Agent stops being declared: one millisecond after its
 * last call plus the idle period. Null when nothing is declared.
 */
export function nextExpiryAt(entries: readonly AgentEntry[], now: string, idleSeconds: number): string | null {
  let earliest: number | null = null;
  for (const entry of entries) {
    if (!isDeclared(entry, now, idleSeconds)) continue;
    const expiry = Date.parse(entry.last_call_at) + idleSeconds * 1000 + 1;
    if (earliest === null || expiry < earliest) earliest = expiry;
  }
  return earliest === null ? null : new Date(earliest).toISOString();
}

/** Does the declaration the router holds differ from what should be declared? */
export function declarationChanged(sent: readonly string[] | null, wanted: readonly AgentDecl[]): boolean {
  if (sent === null) return true;
  if (sent.length !== wanted.length) return true;
  return wanted.some((agent, index) => sent[index] !== agent.agent_id);
}
