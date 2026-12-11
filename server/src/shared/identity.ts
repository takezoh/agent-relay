/** Identity shapes shared by authentication and the surfaces that use it. */

/** A human or machine subject label. */
export const SUBJECT = /^[A-Za-z0-9._:@|-]{1,200}$/;

/** A token is valid only for exactly one application; a shared aud is rejected. */
export function hasExclusiveAudience(claim: unknown, audience: string): boolean {
  return claim === audience || (Array.isArray(claim) && claim.length === 1 && claim[0] === audience);
}
