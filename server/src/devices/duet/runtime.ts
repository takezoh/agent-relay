/** The Duet device runtime: no behaviour beyond the shared MCP tools. */

import type { DeviceContext, DeviceRuntime } from "../../mounts/mcp/device.js";

export function duetRuntime(name: string, ctx: DeviceContext): DeviceRuntime {
  return {
    descriptor: {
      kind: "duet",
      name: () => name,
      agentId: "duet",
      info: () => ({ name: "Duet", platform: "cloudflare-workers", version: "" }),
    },
    tools: () => [],
    async beforeCall() {
      return;
    },
    afterCall() {
      // No post-call state.
    },
  };
}
