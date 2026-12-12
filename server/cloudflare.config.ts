import { readFileSync } from "node:fs";
import { join } from "node:path";
import { bindings, defineConfig, exports as workerExports } from "cf/config";
import { isAgentId } from "./src/contract/agent.js";

const worker = "agent-relay";
const deploy = loadDeployConfig("relay.json");

export default defineConfig(({ mode, isPreview }) => {
  const handoffsEnabled = (mode === "handoffs" || mode === "handoffs-toolsmith") && !isPreview;
  const toolSmith = (mode === "handoffs-toolsmith" || mode === "handoffs-toolsmith-recovery") && !isPreview;
  const humanBindings = (handoffsEnabled || toolSmith) && !isPreview ? toolSmithHumanBindings() : {};
  return {
    worker: {
      name: worker,
      entrypoint: "src/edge/index.ts",
      compatibilityDate: "2026-08-22",
      workersDev: false,
      previewUrls: false,
      domains: deploy.domains,
      exports: {
        MessageRouter: workerExports.durableObject({ storage: "sqlite" }),
        RemoteMcpDevice: workerExports.durableObject({ storage: "sqlite" }),
        Handoff: workerExports.durableObject({ storage: "sqlite" }),
        // Retired when approvals moved to agent-auth. The tombstone removes the
        // provisioned namespace; the records had a 24-hour ceiling.
        DeviceApproval: { type: "durable-object", state: "deleted" },
      },
      env: {
        RELAY_ROUTER: bindings.durableObject({ worker, exportName: "MessageRouter" }),
        REMOTE_MCP: bindings.durableObject({ worker, exportName: "RemoteMcpDevice" }),
        HANDOFFS: bindings.durableObject({ worker, exportName: "Handoff" }),
        RELAY_BLOBS: bindings.r2({ name: "agent-relay-attachments" }),
        RELAY_PUBLIC_ORIGIN: bindings.text(deploy.publicOrigin),
        HANDOFF_BUCKET: bindings.r2({ name: "agent-relay-handoffs" }),
        MUSE_NOTICE_FROM: bindings.text(deploy.museNoticeFrom),
        MUSE_NOTICE_TO: bindings.text(deploy.museNoticeTo),
        MUSE_GMAIL_CLIENT_ID: bindings.secret(),
        MUSE_GMAIL_CLIENT_SECRET: bindings.secret(),
        MUSE_GMAIL_REFRESH_TOKEN: bindings.secret(),
        DEVICE_AUTH: bindings.text("access-jwt"),
        RELAY_DEVICE_GRACE_SECONDS: bindings.text("600"),
        RELAY_MESSAGE_RETENTION_SECONDS: bindings.text("604800"),
        RELAY_AGENTS_STALE_SECONDS: bindings.text("900"),
        RELAY_AGENTS_REFRESH_TIMEOUT_SECONDS: bindings.text("5"),
        RELAY_MCP_AGENT_IDLE_SECONDS: bindings.text("604800"),
        ACCESS_AUD_DEVICE: bindings.secret(),
        ACCESS_AUD_DOTS: bindings.secret(),
        ACCESS_AUD_DUET: bindings.secret(),
        ACCESS_AUD_MCP: bindings.secret(),
        ACCESS_AUD_MUSE: bindings.secret(),
        ACCESS_TEAM_DOMAIN: bindings.secret(),
        DOTS_ACCESS_SUBJECTS: bindings.secret(),
        RELAY_MCP_ADMINS: bindings.secret(),
        RELAY_MCP_LIST_DEVICES_CLIENT_ID: bindings.secret(),
        ...humanBindings,
        ...(handoffsEnabled ? { HANDOFF_ENABLED: bindings.text("true") } : {}),
        ...(toolSmith ? toolSmithHandoffBindings() : {}),
        ...(mode === "handoffs-toolsmith" && !isPreview ? {
          MUSE_UNREAD_SENDER: bindings.text(deploy.museUnreadSender),
        } : {}),
      },
    },
  };
});

function toolSmithHandoffBindings() {
  const config = loadToolSmithConfig("handoff-transport.json");
  if (typeof config.clientId !== "string" || !/^[a-f0-9]{32}\.access$/.test(config.clientId) ||
      !isAgentId(config.agent)) {
    throw new Error("Invalid ToolSmith Handoff identity");
  }
  return {
    HANDOFF_TOOLSMITH_CLIENT_ID: bindings.text(config.clientId),
    HANDOFF_TOOLSMITH_AGENT: bindings.text(config.agent),
  };
}

// The human Access application now covers only /handoff/read/*; device approvals
// live in the separate agent-auth Worker. The historical local configuration file
// name is kept so an existing deployment record still resolves its audience.
function toolSmithHumanBindings() {
  const config = loadToolSmithConfig("approval-deploy.json");
  if (!/^[a-f0-9]{64}$/.test(config.audience)) {
    throw new Error("Invalid human Access audience");
  }
  return {
    ACCESS_AUD_HUMAN: bindings.text(config.audience),
    HANDOFF_ORIGIN: bindings.text(deploy.handoffOrigin),
  };
}

interface DeployConfig {
  domains: string[];
  publicOrigin: string;
  handoffOrigin: string;
  museUnreadSender: string;
  museNoticeFrom: string;
  museNoticeTo: string;
}

/** Deployment values stay out of the repository; this file is local to the operator. */
function loadDeployConfig(file: string): DeployConfig {
  const localAppData = process.env.LOCALAPPDATA;
  if (!localAppData) throw new Error("Deployment requires LOCALAPPDATA (the local deploy config)");
  return JSON.parse(readFileSync(join(localAppData, "AgentRelay", "deploy", file), "utf8")) as DeployConfig;
}

function loadToolSmithConfig(file: string) {
  const localAppData = process.env.LOCALAPPDATA;
  if (!localAppData) throw new Error("The deployment mode requires the Windows ToolSmith configuration");
  return JSON.parse(readFileSync(join(localAppData, "AgentRelay", "ToolSmith", file), "utf8"));
}
