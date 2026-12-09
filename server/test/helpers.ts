/**
 * Shared helpers for the workerd (Miniflare) tests.
 *
 * Every test goes through the real Worker and the real Durable Object: no
 * in-memory store stands in for SQLite. `SELF` uses the bindings configured in
 * vitest.config.ts; `fetchAs` (and the `envOverrides` options) drive the same
 * handler with a different device identity, which is how the per-device
 * visibility tests get two principals without a second deployment.
 */

import { createExecutionContext, env, SELF } from "cloudflare:test";
import { expect } from "vitest";

export const ORIGIN = "https://relay.test";
export const TEST_CLIENT_ID = "test-client-id";
export const TEST_CLIENT_SECRET = "test-client-secret";

export const BOT_DEVELOPER = "c915bfa1-c423-4deb-96f3-3552d45f0222";
export const BOT_REVIEWER = "5b1f0c2e-8a77-4a1e-9a3f-2f6f0c9b7d11";

export const deviceIdFor = (clientId = TEST_CLIENT_ID): string => `stub:${clientId}`;

export interface RpcResponse {
  status: number;
  body: Record<string, unknown>;
}

/** Call the Worker's exported fetch directly with a test-specific env. */
export async function fetchAs(
  path: string,
  init: RequestInit,
  envOverrides: Partial<RelayEnv>,
): Promise<Response> {
  const worker = (await import("../src/index.js")).default;
  return worker.fetch(
    new Request(`${ORIGIN}${path}`, init),
    { ...env, ...envOverrides } as RelayEnv,
    createExecutionContext(),
  );
}

export interface DeviceOptions {
  clientId?: string;
  secret?: string;
  /** Sent as `X-Relay-Host` on `/ws/device`, as a daemon does. */
  host?: string;
  envOverrides?: Partial<RelayEnv>;
}

function authHeaders(options: DeviceOptions): Record<string, string> {
  return {
    "cf-access-client-id": options.clientId ?? TEST_CLIENT_ID,
    "cf-access-client-secret": options.secret ?? TEST_CLIENT_SECRET,
  };
}

export async function mcp(
  message: Record<string, unknown>,
  options: DeviceOptions = {},
): Promise<RpcResponse> {
  const init: RequestInit = {
    method: "POST",
    headers: { "content-type": "application/json", ...authHeaders(options) },
    body: JSON.stringify(message),
  };
  const response = options.envOverrides
    ? await fetchAs("/mcp", init, options.envOverrides)
    : await SELF.fetch(`${ORIGIN}/mcp`, init);
  const text = await response.text();
  return {
    status: response.status,
    body: text === "" ? {} : (JSON.parse(text) as Record<string, unknown>),
  };
}

let rpcId = 0;

/** Call one MCP tool and return its `structuredContent`. */
export async function callTool(
  name: string,
  args: Record<string, unknown> = {},
  options: DeviceOptions = {},
): Promise<Record<string, unknown>> {
  const response = await mcp(
    {
      jsonrpc: "2.0",
      id: (rpcId += 1),
      method: "tools/call",
      params: { name, arguments: args },
    },
    options,
  );
  expect(response.status, JSON.stringify(response.body)).toBe(200);
  const result = response.body.result as Record<string, unknown> | undefined;
  expect(result, JSON.stringify(response.body)).toBeDefined();
  return result?.structuredContent as Record<string, unknown>;
}

export interface OpenedSocket {
  socket: WebSocket;
  frames: Record<string, unknown>[];
  closed: Promise<void>;
  /** First matching frame, including ones already received. */
  nextFrame(match?: (frame: Record<string, unknown>) => boolean): Promise<Record<string, unknown>>;
  /** First matching frame received after this call (no stale matches). */
  nextNewFrame(
    match?: (frame: Record<string, unknown>) => boolean,
  ): Promise<Record<string, unknown>>;
  send(frame: Record<string, unknown>): void;
  /**
   * Answer every `bots_refresh` with this bot list, as a daemon would. Without
   * it the socket stays silent, so the router's bounded wait expires.
   */
  answerRefreshWith(bots: { bot_id: string; name: string }[]): void;
  close(): void;
}

/**
 * Open the daemon WebSocket through the Worker (auth included) and collect
 * frames.
 */
export async function connectDevice(options: DeviceOptions = {}): Promise<OpenedSocket> {
  const init: RequestInit = {
    headers: {
      upgrade: "websocket",
      ...authHeaders(options),
      ...(options.host === undefined ? {} : { "x-relay-host": options.host }),
    },
  };
  const response = options.envOverrides
    ? await fetchAs("/ws/device", init, options.envOverrides)
    : await SELF.fetch(`${ORIGIN}/ws/device`, init);
  return openDeviceSocket(response);
}

export function openDeviceSocket(response: Response): OpenedSocket {
  expect(response.status).toBe(101);
  const socket = response.webSocket;
  if (!socket) throw new Error("Missing device WebSocket");
  socket.accept();

  const frames: Record<string, unknown>[] = [];
  interface Waiter {
    match: (frame: Record<string, unknown>) => boolean;
    resolve: (frame: Record<string, unknown>) => void;
    timer: ReturnType<typeof setTimeout>;
  }
  const waiters: Waiter[] = [];
  let closedResolve: () => void = () => undefined;
  const closed = new Promise<void>((resolve) => {
    closedResolve = resolve;
  });

  let refreshAnswer: { bot_id: string; name: string }[] | null = null;
  socket.addEventListener("message", (event) => {
    const frame = JSON.parse(String(event.data)) as Record<string, unknown>;
    frames.push(frame);
    if (frame.type === "bots_refresh" && refreshAnswer !== null) {
      socket.send(
        JSON.stringify({
          type: "bots_snapshot",
          observed_at: new Date().toISOString(),
          bots: refreshAnswer,
        }),
      );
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

  // `nextNewFrame` consumes frames: it starts after the last frame it returned,
  // but still sees frames that arrived before the call (dispatch frames often
  // land while the MCP response is still in flight).
  let cursor = 0;
  const wait = (
    match: (frame: Record<string, unknown>) => boolean,
    from: number,
    consume: boolean,
  ) => {
    const index = frames.findIndex((frame, position) => position >= from && match(frame));
    if (index >= 0) {
      if (consume) cursor = index + 1;
      return Promise.resolve(frames[index]!);
    }
    return new Promise<Record<string, unknown>>((resolve, reject) => {
      const timer = setTimeout(() => {
        const position = waiters.findIndex((waiter) => waiter.timer === timer);
        if (position >= 0) waiters.splice(position, 1);
        reject(new Error(`no matching frame within 2s; received: ${JSON.stringify(frames)}`));
      }, 2000);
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

  return {
    socket,
    frames,
    closed,
    send(frame) {
      socket.send(JSON.stringify(frame));
    },
    answerRefreshWith(bots) {
      refreshAnswer = bots;
    },
    nextFrame(match = () => true) {
      return wait(match, 0, false);
    },
    nextNewFrame(match = () => true) {
      return wait(match, cursor, true);
    },
    close() {
      try {
        socket.close(1000, "test done");
      } catch {
        // already closed
      }
    },
  };
}

export const DEFAULT_BOTS = [
  { bot_id: BOT_DEVELOPER, name: "Developer", specialty: "coding" },
  // Paused is informational: this bot is still delivered to (protocol/README).
  { bot_id: BOT_REVIEWER, name: "Reviewer", paused: true },
];

/**
 * Send `hello` with a bot snapshot and wait for the router's welcome.
 * `observedAt` is the daemon's claim of when it read the list. Pass null to
 * claim no observation (the router then keeps the snapshot it has); an
 * omitted argument means "observed now".
 */
export async function sayHello(
  device: OpenedSocket,
  bots: Array<{ bot_id: string; name: string; specialty?: string; paused?: boolean }> = DEFAULT_BOTS,
  deviceInfo: { name?: string; platform?: string } = { name: "test-laptop", platform: "linux" },
  observedAt: string | null = new Date().toISOString(),
): Promise<Record<string, unknown>> {
  const before = device.frames.length;
  device.send({
    type: "hello",
    protocol: 1,
    ...(observedAt === null ? {} : { observed_at: observedAt }),
    device: deviceInfo,
    bots,
  });
  return device.nextFrame(
    (frame) => frame.type === "welcome" && device.frames.indexOf(frame) >= before,
  );
}

export function routerStub(): DurableObjectStub {
  const namespace = env.RELAY_ROUTER;
  return namespace.get(namespace.idFromName("router"));
}
