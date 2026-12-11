/**
 * Operations the router hosts on behalf of a surface, registered at the edge.
 *
 * The router must not import a surface. The edge imports the surface module for
 * its side effect, and the router asks the registry for a handler. The only
 * operation extension today is the local Handoff allocation.
 */

import type { AgentRef } from "../contract/agent.js";
import type { HandoffOp } from "../contract/frames.js";
import type { OpResult } from "./app/ops.js";

export interface OpExtension {
  handle(op: HandoffOp, args: Record<string, unknown>): Promise<OpResult>;
}

export type ExtensionFactory = (env: RelayEnv, caller: AgentRef) => OpExtension | undefined;

const factories: ExtensionFactory[] = [];

export function registerOpExtension(factory: ExtensionFactory): void {
  factories.push(factory);
}

export function extensionFor(env: RelayEnv, caller: AgentRef): OpExtension | undefined {
  for (const factory of factories) {
    const extension = factory(env, caller);
    if (extension) return extension;
  }
  return;
}
