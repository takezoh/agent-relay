/**
 * One frame from a device, handled without knowing which transport carried it.
 *
 * The WebSocket and an HTTP delivery differ only in how a reply leaves and
 * whether there is a connection to greet; everything about what a frame means
 * lives here, so the router has one entrance instead of one per transport.
 */

import type { DeviceFrame, RouterFrame } from "../../contract/frames.js";
import type { StorePort } from "../ports/store.js";
import type { Transfers } from "../worker/transfers.js";
import type { RelaySettings } from "../../shared/settings.js";
import type { Principal } from "../client.js";
import type { RefreshOutcome } from "../domain/directory.js";
import type { ToolCallOutcome, ToolCallRequest } from "./ops.js";
import { runOp } from "./ops.js";
import { agentOf, senderFor } from "../../contract/agent.js";
import { PROTOCOL_VERSION } from "../../contract/frames.js";
import { extensionFor } from "../extensions.js";
import { clampObservedAt } from "../domain/directory.js";
import { newMessageId, retentionCutoff } from "../domain/messaging.js";
import { resyncTargets } from "../domain/notify.js";
import { TransferError } from "../domain/transfers.js";

/** What the frame handler needs from the router; no transport in sight. */
export interface FrameHost {
  readonly store: StorePort;
  readonly transfers: Transfers;
  readonly env: Parameters<typeof extensionFor>[0];
  readonly pendingTools: Map<string, { deviceId: string; finish(outcome: ToolCallOutcome): void }>;
  openSockets(deviceId: string): WebSocket[];
  requestRefresh(deviceId: string, settings: RelaySettings): Promise<RefreshOutcome>;
  resolveRefresh(deviceId: string, outcome: RefreshOutcome): void;
  notify(deviceId: string, agentId: string): void;
  callTool(deviceId: string, request: ToolCallRequest): Promise<ToolCallOutcome>;
}

/** The device a frame is attributed to: the credential, never the frame. */
export interface FrameDevice {
  readonly id: string;
  readonly principal: Principal;
  readonly connectedAt: string;
}

/** Where a reply goes. A socket writes it out; an HTTP delivery answers with it. */
export interface FrameReply {
  send(frame: RouterFrame): void;
  close(code: number, reason: string): void;
  /** The transport now knows this device said hello; a delivery has nothing to do. */
  greeted(): void;
}

export async function handleFrame(
  host: FrameHost,
  device: FrameDevice,
  frame: DeviceFrame,
  now: string,
  settings: RelaySettings,
  reply: FrameReply,
): Promise<void> {
    const deviceId = device.id;
    switch (frame.type) {
      case "hello": {
        if (frame.protocol !== PROTOCOL_VERSION) {
          reply.send({
            type: "error",
            code: "protocol_mismatch",
            message: `This router speaks protocol ${PROTOCOL_VERSION}; the device sent ${frame.protocol}.`,
          });
          reply.close(1002, "protocol mismatch");
          return;
        }
        host.store.upsertDevice({
          device_id: deviceId,
          ...(frame.device.name ? { name: frame.device.name } : {}),
          ...(frame.device.platform ? { platform: frame.device.platform } : {}),
          ...(frame.device.version ? { version: frame.device.version } : {}),
          connected_at: device.connectedAt,
          last_seen: now,
        });
        // A hello without observed_at claims no observation: keep the list.
        if (frame.observed_at !== undefined) {
          host.store.replaceAgents(deviceId, frame.agents, clampObservedAt(frame.observed_at, now));
        }
        // The device always knows its tools: a hello without them declares none.
        host.store.replaceDeviceTools(deviceId, frame.tools ?? [], frame.skipped_tools ?? 0, now);
        reply.greeted();
        const declared = host.store.listAgents(deviceId).map((agent) => agent.agent_id);
        reply.send({ type: "welcome", protocol: PROTOCOL_VERSION, device_id: deviceId, agents: declared.length });
        // Resync: a notify lost while the device was away is made good here;
        // a message the device already notified is left alone.
        const waiting = host.store.agentsWithUnnotified(deviceId, retentionCutoff(now, settings.retentionSeconds));
        for (const agentId of resyncTargets(declared, waiting)) {
          reply.send({ type: "notify", agent_id: agentId });
        }
        return;
      }

      case "agents_snapshot":
        // Stored even when no refresh is pending: a late answer is still a real
        // observation, and a device may send it whenever its Agents change.
        host.store.replaceAgents(deviceId, frame.agents, clampObservedAt(frame.observed_at, now));
        host.resolveRefresh(deviceId, { ok: true });
        return;

      case "tools_snapshot":
        host.store.replaceDeviceTools(deviceId, frame.tools, frame.skipped_tools, now);
        return;

      case "tool_result": {
        const pending = host.pendingTools.get(frame.call_id);
        // Only the device the call went to can answer it; a late answer is dropped.
        if (!pending || pending.deviceId !== deviceId) return;
        pending.finish(frame.ok ? { kind: "result", result: frame.result } : { kind: "refused", error: frame.error });
        return;
      }

      case "agents_refresh_failed":
        host.store.setAgentsRefreshError(deviceId, `${frame.code}: ${frame.reason}`);
        host.resolveRefresh(deviceId, { ok: false, code: frame.code, reason: frame.reason });
        return;

      case "call": {
        // The device half of the sender is the credential; the frame says only
        // which caller on it: a declared Agent, or the device itself.
        const caller = senderFor(frame.sender, deviceId);
        const agent = agentOf(caller);
        const extension = agent ? extensionFor(host.env, agent) : undefined;
        const result = await runOp(frame.op, frame.args, {
          store: host.store,
          caller,
          principal: device.principal,
          handoff: extension ? (op, args) => extension.handle(op, args) : undefined,
          transfers: host.transfers,
          now,
          settings,
          isConnected: (id) => host.openSockets(id).length > 0,
          refreshAgents: (id) => host.requestRefresh(id, settings),
          notify: (id, agentId) => host.notify(id, agentId),
          newMessageId,
          callTool: (id, request) => host.callTool(id, request),
        }).catch(e => {
          if (!(e instanceof TransferError)) throw e;
          return {ok:false,error:{code:e.code,message:e.message,status:e.status,missing_chunks:e.details}};
        });
        reply.send({ type: "call_result", call_id: frame.call_id, ...result } as RouterFrame);
        return;
      }

      case "ping":
        reply.send({ type: "pong" });
        return;
    }
  }
