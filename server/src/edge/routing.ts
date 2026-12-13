/**
 * HTTP routing as a pure function: no Worker globals, no I/O, no clock. The
 * Worker entry turns the returned plan into a Response.
 *
 *   GET  /healthz           health, no authentication
 *   GET  /device/ws         a device's WebSocket to the router (Service Token)
 *   POST /device/webhook    one frame from a device, over HTTP (same Service Token)
 *   POST /<device>/mcp      an MCP client of that device (owner login)
 */

export type RouteMatch =
  | { kind: "health" }
  | { kind: "device-ws" }
  | { kind: "device-webhook" }
  | { kind: "dedicated-mcp"; device: McpDevice }
  | { kind: "error"; status: number; code: string; message: string };

export const MAX_PATH_LENGTH = 512;
/** The device WebSocket. Every device route is under `/device/`. */
export const DEVICE_WS_PATH = "/device/ws";
/** One frame per request: a webhook configures nothing and keeps nothing. */
export const DEVICE_WEBHOOK_PATH = "/device/webhook";
export type McpDevice = "muse" | "duet" | "dots";

export function normalisePath(rawPath: string): string {
  let path = rawPath.split("?")[0]?.split("#")[0] ?? "/";
  if (!path.startsWith("/")) path = `/${path}`;
  path = path.replace(/\/{2,}/g, "/");
  if (path.length > 1 && path.endsWith("/")) path = path.slice(0, -1);
  return path;
}

export function matchRoute(request: { method: string; path: string }): RouteMatch {
  const method = (request.method || "GET").toUpperCase();
  const path = normalisePath(request.path);

  if (path.length > MAX_PATH_LENGTH) {
    return errorMatch(414, "path_too_long", "Request path is too long.");
  }
  if (path === "/healthz") {
    return method === "GET" ? { kind: "health" } : methodNotAllowed("GET", path);
  }
  // Everything a device calls lives under /device/ (one Access application,
  // path /device/*). Only the WebSocket exists today; the old /ws/device is gone
  // with protocol v1 and has no alias.
  if (path === DEVICE_WS_PATH) {
    return method === "GET" ? { kind: "device-ws" } : methodNotAllowed("GET", path);
  }
  if (path === DEVICE_WEBHOOK_PATH) {
    return method === "POST" ? { kind: "device-webhook" } : methodNotAllowed("POST", path);
  }
  for (const device of ["muse", "duet", "dots"] satisfies McpDevice[]) {
    if (path === `/${device}/mcp`) {
      return method === "POST" ? { kind: "dedicated-mcp", device } : methodNotAllowed("POST", path);
    }
  }
  return errorMatch(404, "not_found", `No route for ${path}.`);
}

function methodNotAllowed(allowed: string, path: string): RouteMatch {
  return errorMatch(405, "method_not_allowed", `Use ${allowed} for ${path}.`);
}

function errorMatch(status: number, code: string, message: string): RouteMatch {
  return { kind: "error", status, code, message };
}

/** Health payload, pure so a test can pin the shape. */
export function healthBody(info: { version: string; now: string; deviceAuthMode: string }): Record<string, unknown> {
  return {
    ok: true,
    service: "relay-server",
    version: info.version,
    deviceAuth: info.deviceAuthMode,
    now: info.now,
  };
}
