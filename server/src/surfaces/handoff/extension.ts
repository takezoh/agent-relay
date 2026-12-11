/** Register the local Handoff operation with the router when the edge loads. */

import { formatAgentRef } from "../../contract/agent.js";
import { registerOpExtension } from "../../router/extensions.js";
import { handoffConfig } from "./http.js";
import { runHandoff } from "./mcp.js";

registerOpExtension((env, caller) => {
  const config = handoffConfig(env);
  if (!config || !caller.device_id.startsWith("ws:") || env.HANDOFF_LOCAL_AGENT !== formatAgentRef(caller)) {
    return;
  }
  return {
    handle: (op, args) =>
      runHandoff(config, { kind: "local", device: caller.device_id, agent: caller.agent_id }, op, args),
  };
});
