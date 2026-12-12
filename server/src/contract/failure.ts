/** The frozen failure shape every operation returns; pure and shared. */

export interface Failure {
  ok: false;
  code: string;
  message: string;
  status: number;
}

export function failure(code: string, message: string, status: number): Failure {
  return { ok: false, code, message, status };
}

export function utf8Length(text: string): number {
  return new TextEncoder().encode(text).length;
}
