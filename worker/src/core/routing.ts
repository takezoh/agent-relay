/**
 * HTTP routing as a pure function: no Worker globals, no I/O, no clock. The
 * Worker entry turns the returned plan into a Response.
 */

export type RouteKind = "mcp" | "device-ws" | "health";

export type RouteMatch =
  | { kind: RouteKind; path: string }
  | { kind: "error"; status: number; code: string; message: string };

export const ROUTES: ReadonlyArray<{ kind: RouteKind; method: string; path: string }> = [
  { kind: "health", method: "GET", path: "/healthz" },
  { kind: "mcp", method: "POST", path: "/mcp" },
  { kind: "device-ws", method: "GET", path: "/ws/device" },
];

export const MAX_PATH_LENGTH = 512;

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

  const known = ROUTES.filter((route) => route.path === path);
  if (known.length === 0) {
    return errorMatch(404, "not_found", `No route for ${path}.`);
  }
  const matched = known.find((route) => route.method === method);
  if (!matched) {
    const allowed = known.map((route) => route.method).join(", ");
    return errorMatch(405, "method_not_allowed", `Use ${allowed} for ${path}.`);
  }
  return { kind: matched.kind, path };
}

function errorMatch(status: number, code: string, message: string): RouteMatch {
  return { kind: "error", status, code, message };
}

/** Health payload, pure so a test can pin the shape. */
export function healthBody(info: {
  version: string;
  now: string;
  deviceAuthMode: string;
}): Record<string, unknown> {
  return {
    ok: true,
    service: "muse-bridge-worker",
    version: info.version,
    deviceAuth: info.deviceAuthMode,
    now: info.now,
  };
}
