/**
 * New-message events. Pure.
 *
 * Delivery is the stored inbox; a `notify { agent_id }` frame only tells a
 * connected device that one of its Agents has a message it has not notified
 * yet. It is a hint: the router keeps no record of the frame, and a lost one is
 * made good by the resync on the device's next hello (every declared Agent with
 * an unnotified message is notified again). What a device does with it is its
 * own business; the message state says whether it has.
 */

/** After a message is stored: notify the recipient device if it can hear it. */
export function notifyOnStore(input: {
  recipientConnected: boolean;
  recipientDeclared: boolean;
}): boolean {
  return input.recipientConnected && input.recipientDeclared;
}

/**
 * After a hello: every declared Agent that has a message its device has not
 * notified, in declaration order. A notified message is left alone even when
 * the Agent has not read it: the device's job is done, and the Agent's poll
 * covers what the notification did not. An Agent that is not declared is not
 * notified; its mail waits until it is declared again or the retention ends.
 */
export function resyncTargets(
  declaredAgentIds: readonly string[],
  agentsWithUnnotified: readonly string[],
): string[] {
  const waiting = new Set(agentsWithUnnotified);
  return declaredAgentIds.filter((agentId) => waiting.has(agentId));
}
