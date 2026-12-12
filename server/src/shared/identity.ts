/** Identity shapes shared by authentication and the surfaces that use it. */

/** A human or machine subject label. */
export const SUBJECT = /^[A-Za-z0-9._:@|-]{1,200}$/;

/** A token is valid only for exactly one application; a shared aud is rejected. */
export function hasExclusiveAudience(claim: unknown, audience: string): boolean {
  return claim === audience || (Array.isArray(claim) && claim.length === 1 && claim[0] === audience);
}

/** Length-independent comparison, so a wrong secret leaks no timing hint. */
export function constantTimeEqual(a: string, b: string): boolean {
  const left = typeof a === "string" ? a : "";
  const right = typeof b === "string" ? b : "";
  const length = Math.max(left.length, right.length);
  let diff = left.length ^ right.length;
  for (let i = 0; i < length; i += 1) {
    diff |= (left.charCodeAt(i) || 0) ^ (right.charCodeAt(i) || 0);
  }
  return diff === 0;
}
