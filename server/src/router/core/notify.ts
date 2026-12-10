/**
 * New-message events. Pure.
 *
 * Delivery is the stored inbox; a `notify { agent_id }` frame only tells a
 * connected device that one of its Agents has unread messages. It is a hint:
 * the router keeps no record of it, and a lost one is made good by the resync
 * on the device's next hello (every declared Agent with unread mail is notified
 * again). What a device does with it is its own business.
 */

/** After a message is stored: notify the recipient device if it can hear it. */
export function notifyOnStore(input: {
  recipientConnected: boolean;
  recipientDeclared: boolean;
}): boolean {
  return input.recipientConnected && input.recipientDeclared;
}

/**
 * After a hello: every declared Agent that has unread mail, in declaration
 * order. An Agent that is not declared is not notified; its mail waits in the
 * inbox until it is declared again or the retention period ends.
 */
export function resyncTargets(
  declaredAgentIds: readonly string[],
  agentsWithUnread: readonly string[],
): string[] {
  const unread = new Set(agentsWithUnread);
  return declaredAgentIds.filter((agentId) => unread.has(agentId));
}
