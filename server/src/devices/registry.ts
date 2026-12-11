import type { DeviceDescriptor } from "../contract/device.js";

/** Device name prefixes and owners. The mount picks one descriptor per route. */
const MUSE_NAME = "remote-mcp";

export const muse: DeviceDescriptor = {
  kind: "muse",
  name: () => MUSE_NAME,
  agentId: "muse",
  info: () => ({ name: "Muse", platform: "cloudflare-workers", version: "" }),
};

export const duet: DeviceDescriptor = {
  kind: "duet",
  name: () => "duet",
  agentId: "duet",
  info: () => ({ name: "Duet", platform: "cloudflare-workers", version: "" }),
};

export const dots: DeviceDescriptor = {
  kind: "dots",
  name: (owner) => `dots:${owner}`,
  agentId: "dots",
  info: () => ({ name: "Dots", platform: "cloudflare-workers", version: "" }),
};

export const DEVICES = { muse, duet, dots } as const;

/** The descriptor for a wire device name, or Muse for the legacy shared name. */
export function descriptorFor(name: string): DeviceDescriptor {
  if (name.startsWith("dots:")) return dots;
  if (name === "duet") return duet;
  return muse;
}

import type { DeviceContext, DeviceRuntime } from "../mounts/mcp/device.js";
import { dotsRuntime } from "./dots/runtime.js";
import { duetRuntime } from "./duet/runtime.js";
import { museRuntime } from "./muse/runtime.js";

/** The runtime for a wire device name. Muse is the default shared object. */
export function runtimeFor(name: string, owner: string, ctx: DeviceContext): DeviceRuntime {
  if (name.startsWith("dots:")) return dotsRuntime(name, owner, ctx);
  if (name === "duet") return duetRuntime(name, ctx);
  return museRuntime(name, ctx);
}
