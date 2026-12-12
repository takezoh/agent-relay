/**
 * Shared helpers for the workerd (Miniflare) tests.
 *
 * Every integration test goes through the real Worker and the real Durable
 * Objects. A test device is a WebSocket opened on `/device/ws` that speaks
 * protocol v1 by hand: hello, agents_snapshot, call.
 */

import { createExecutionContext, env, SELF } from "cloudflare:test";
import { expect } from "vitest";

export const ORIGIN = "https://relay.test";
export const TEST_CLIENT_ID = "test-client-id";
export const TEST_CLIENT_SECRET = "test-client-secret";

export const BOT_DEVELOPER = "c915bfa1-c423-4deb-96f3-3552d45f0222";
export const BOT_REVIEWER = "5b1f0c2e-8a77-4a1e-9a3f-2f6f0c9b7d11";

/** The device id the Worker derives for a stub credential and an optional host. */
export const deviceIdFor = (clientId = TEST_CLIENT_ID, host?: string): string =>
  host === undefined ? `ws:${clientId}` : `ws:${clientId}:${host}`;

/** Call the Worker's exported fetch directly with a test-specific env. */
export async function fetchAs(path: string, init: RequestInit, envOverrides: Partial<RelayEnv>): Promise<Response> {
  const worker = (await import("../src/edge/index.js")).default;
  return worker.fetch(new Request(`${ORIGIN}${path}`, init), { ...env, ...envOverrides } as RelayEnv, createExecutionContext());
}

export interface DeviceOptions {
  clientId?: string;
  secret?: string;
  /** Sent as `X-Relay-Host` on `/device/ws`, as a daemon does. */
  host?: string;
  envOverrides?: Partial<RelayEnv>;
}

export function authHeaders(options: DeviceOptions = {}): Record<string, string> {
  return {
    "cf-access-client-id": options.clientId ?? TEST_CLIENT_ID,
    "cf-access-client-secret": options.secret ?? TEST_CLIENT_SECRET,
  };
}

export type Frame = Record<string, unknown>;

export interface AgentDeclaration {
  agent_id: string;
  name: string;
  description?: string;
  paused?: boolean;
}

export interface OpenedSocket {
  socket: WebSocket;
  frames: Frame[];
  closed: Promise<void>;
  /** First matching frame, including ones already received. */
  nextFrame(match?: (frame: Frame) => boolean): Promise<Frame>;
  /** First matching frame received after the last one this returned. */
  nextNewFrame(match?: (frame: Frame) => boolean): Promise<Frame>;
  send(frame: Frame): void;
  /** Answer every agents_refresh with this list, as a device would; null stops answering. */
  answerRefreshWith(agents: AgentDeclaration[] | null): void;
  /** One call from one of the device's Agents; resolves with its call_result. */
  call(agentId: string, op: string, args?: Record<string, unknown>): Promise<Frame>;
  /** One call from the device itself (it sends; it never reads). */
  callAsDevice(op: string, args?: Record<string, unknown>): Promise<Frame>;
  close(): void;
}

let callSeq = 0;

/** Open a device WebSocket through the Worker (auth included). */
export async function connectDevice(options: DeviceOptions = {}): Promise<OpenedSocket> {
  const init: RequestInit = {
    headers: {
      upgrade: "websocket",
      ...authHeaders(options),
      ...(options.host === undefined ? {} : { "x-relay-host": options.host }),
    },
  };
  const response = options.envOverrides
    ? await fetchAs("/device/ws", init, options.envOverrides)
    : await SELF.fetch(`${ORIGIN}/device/ws`, init);
  return openDeviceSocket(response);
}

export function openDeviceSocket(response: Response): OpenedSocket {
  expect(response.status).toBe(101);
  const socket = response.webSocket;
  if (!socket) throw new Error("Missing device WebSocket");
  socket.accept();

  const frames: Frame[] = [];
  interface Waiter {
    match: (frame: Frame) => boolean;
    resolve: (frame: Frame) => void;
    timer: ReturnType<typeof setTimeout>;
  }
  const waiters: Waiter[] = [];
  let closedResolve: () => void = () => undefined;
  const closed = new Promise<void>((resolve) => {
    closedResolve = resolve;
  });

  let refreshAnswer: AgentDeclaration[] | null = null;
  socket.addEventListener("message", (event) => {
    const frame = JSON.parse(String(event.data)) as Frame;
    frames.push(frame);
    if (frame.type === "agents_refresh" && refreshAnswer !== null) {
      socket.send(JSON.stringify({ type: "agents_snapshot", observed_at: new Date().toISOString(), agents: refreshAnswer }));
    }
    for (let i = waiters.length - 1; i >= 0; i -= 1) {
      const waiter = waiters[i]!;
      if (waiter.match(frame)) {
        clearTimeout(waiter.timer);
        waiters.splice(i, 1);
        waiter.resolve(frame);
      }
    }
  });
  socket.addEventListener("close", () => closedResolve());

  let cursor = 0;
  const wait = (match: (frame: Frame) => boolean, from: number, consume: boolean) => {
    const index = frames.findIndex((frame, position) => position >= from && match(frame));
    if (index >= 0) {
      if (consume) cursor = index + 1;
      return Promise.resolve(frames[index]!);
    }
    return new Promise<Frame>((resolve, reject) => {
      const timer = setTimeout(() => {
        const position = waiters.findIndex((waiter) => waiter.timer === timer);
        if (position >= 0) waiters.splice(position, 1);
        reject(new Error(`no matching frame within 3s; received: ${JSON.stringify(frames)}`));
      }, 3000);
      waiters.push({
        match,
        resolve: (frame) => {
          if (consume) cursor = frames.length;
          resolve(frame);
        },
        timer,
      });
    });
  };

  const callWith = (sender: Frame, op: string, args: Record<string, unknown>) => {
    const callId = `c_${(callSeq += 1)}`;
    const answer = wait((frame) => frame.type === "call_result" && frame.call_id === callId, frames.length, false);
    opened.send({ type: "call", call_id: callId, sender, op, args });
    return answer;
  };

  const opened: OpenedSocket = {
    socket,
    frames,
    closed,
    send(frame) {
      socket.send(JSON.stringify(frame));
    },
    answerRefreshWith(agents) {
      refreshAnswer = agents;
    },
    nextFrame(match = () => true) {
      return wait(match, 0, false);
    },
    nextNewFrame(match = () => true) {
      return wait(match, cursor, true);
    },
    async call(agentId, op, args = {}) {
      return callWith({ kind: "agent", agent_id: agentId }, op, args);
    },
    async callAsDevice(op, args = {}) {
      return callWith({ kind: "device" }, op, args);
    },
    close() {
      try {
        socket.close(1000, "test done");
      } catch {
        // already closed
      }
    },
  };
  return opened;
}

export const DEFAULT_AGENTS: AgentDeclaration[] = [
  { agent_id: BOT_DEVELOPER, name: "Developer", description: "coding" },
  { agent_id: BOT_REVIEWER, name: "Reviewer", paused: true },
];

/**
 * Send hello with an Agent list and wait for welcome. Pass `observedAt: null`
 * to claim no observation (the router keeps the list it has). The device also
 * answers later agents_refresh frames with the same list.
 */
export async function sayHello(
  device: OpenedSocket,
  agents: AgentDeclaration[] = DEFAULT_AGENTS,
  info: { name?: string; platform?: string; version?: string } = {
    name: "test-laptop",
    platform: "linux",
    version: "test",
  },
  observedAt: string | null = new Date().toISOString(),
): Promise<Frame> {
  const before = device.frames.length;
  device.answerRefreshWith(agents);
  device.send({
    type: "hello",
    protocol: 1,
    ...(observedAt === null ? {} : { observed_at: observedAt }),
    device: info,
    agents,
  });
  return device.nextFrame((frame) => frame.type === "welcome" && device.frames.indexOf(frame) >= before);
}

/** The result of an ok call_result, or a failed expectation. */
export function okResult(frame: Frame): Record<string, unknown> {
  expect(frame.ok, JSON.stringify(frame)).toBe(true);
  return frame.result as Record<string, unknown>;
}

/** The error code of a failed call_result. */
export function errorCode(frame: Frame): string {
  expect(frame.ok, JSON.stringify(frame)).toBe(false);
  return (frame.error as { code: string }).code;
}

export function routerStub(): DurableObjectStub {
  const namespace = env.RELAY_ROUTER;
  return namespace.get(namespace.idFromName("router"));
}
