import { authenticateHuman, humanAccessConfig } from "../../shared/auth/human.js";
import { ID } from "./batch.js";
import { handoffPage, READ_SCRIPT, WRITE_SCRIPT } from "./pages.js";

export type HandoffConfig = NonNullable<ReturnType<typeof humanAccessConfig>> & {
  namespace: DurableObjectNamespace;
};

export function handoffConfig(env: RelayEnv): HandoffConfig | undefined {
  if (env.HANDOFF_ENABLED !== "true") return;
  const human = humanAccessConfig(env);
  if (human && env.HANDOFFS && env.HANDOFF_BUCKET) return { ...human, namespace: env.HANDOFFS };
}

export function handoffStub(config: HandoffConfig, id: string): DurableObjectStub {
  return config.namespace.get(config.namespace.idFromName(id));
}

export async function handoffHttp(request: Request, url: URL, env: RelayEnv): Promise<Response> {
  const config = handoffConfig(env);
  const reply = await serve(request, url, config).catch(() => new Response(null, { status: 503 }));
  const response = new Response(reply.body, reply);
  response.headers.set("cache-control", "no-store");
  response.headers.set("referrer-policy", "no-referrer");
  response.headers.set("x-content-type-options", "nosniff");
  response.headers.set("x-frame-options", "DENY");
  return response;
}

async function serve(request: Request, url: URL, config?: HandoffConfig): Promise<Response> {
  if (!config || url.origin !== config.origin) return new Response(null, { status: 404 });
  const match = /^\/handoff\/(write|read)\/([a-f0-9]{32})(\/data)?$/.exec(url.pathname);
  if (!match) {
    const script = url.pathname === "/handoff/assets/write.js" ? WRITE_SCRIPT :
      url.pathname === "/handoff/assets/read.js" ? READ_SCRIPT : undefined;
    return script && request.method === "GET"
      ? new Response(script, { headers: { "content-type": "application/javascript; charset=utf-8" } })
      : new Response(null, { status: 404 });
  }
  const [, kind, id, data] = match;
  if (!id || !ID.test(id)) return new Response(null, { status: 404 });
  const stub = handoffStub(config, id);
  if (kind === "write" && !data) {
    if (request.method === "GET" || request.method === "HEAD") {
      const page = handoffPage("write");
      return request.method === "HEAD" ? new Response(null, page) : page;
    }
    if (request.method === "POST") {
      const origin = request.headers.get("origin");
      if (origin && origin !== config.origin) return new Response(null, { status: 403 });
      const headers = new Headers();
      for (const name of ["content-type", "content-length", "x-handoff-write-token"]) {
        const value = request.headers.get(name);
        if (value !== null) headers.set(name, value);
      }
      return stub.fetch("https://handoff.internal/submit", { method: "POST", body: request.body, headers });
    }
  }
  if (kind !== "read" || request.method !== "GET") return new Response(null, { status: 405 });

  const reader = await authenticateHuman(request, config);
  if ("status" in reader) return new Response(null, { status: reader.status });
  const endpoint = data ? "read" : "authorize-reader";
  const response = await stub.fetch(`https://handoff.internal/${endpoint}`, { headers: { "x-handoff-recipient": reader.subject } });
  return !data && response.status === 204 ? handoffPage("read") : response;
}
