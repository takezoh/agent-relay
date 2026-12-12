#!/usr/bin/env node
// Enforces the layer boundaries in server/src.
//
// contract/ is a leaf; shared/ and router/ do not reach into devices, mounts,
// surfaces or edge; devices do not reach edge/surfaces or router/worker; mounts
// and surfaces do not reach router/worker or edge.
import { readdirSync, readFileSync } from "node:fs";
import { dirname, join, relative, resolve, sep } from "node:path";

const root = process.cwd();
const src = join(root, "server", "src");

function walk(dir) {
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const path = join(dir, entry.name);
    return entry.isDirectory() ? walk(path) : [path];
  });
}

const spec = /(?:from\s+|import\()\s*["']([^"']+)["']/;
const violations = [];
const forbidden = (from, to) => {
  const [layer, ...rest] = to.split("/");
  const path = to;
  if (from === "contract") return layer !== "contract";
  if (from === "shared") return layer !== "shared";
  if (from === "router") return ["devices", "mounts", "surfaces", "edge"].includes(layer);
  if (from === "devices") {
    if (["edge", "surfaces"].includes(layer)) return true;
    if (layer === "router" && path.startsWith("router/worker")) return true;
    if (layer === "mounts" && path.replace(/\.js$/, ".ts") !== "mounts/mcp/device.ts") return true;
  }
  if (from === "mounts") {
    if (layer === "edge") return true;
    if (layer === "router" && path.startsWith("router/worker")) return true;
  }
  if (from === "surfaces") {
    if (["edge", "mounts"].includes(layer)) return true;
    if (layer === "router" && path.startsWith("router/worker")) return true;
  }
  return false;
};

for (const file of walk(src)) {
  if (!file.endsWith(".ts")) continue;
  const from = relative(src, file).split(sep).join("/").split("/")[0];
  const lines = readFileSync(file, "utf8").split(/\r?\n/);
  lines.forEach((line, index) => {
    const match = spec.exec(line);
    if (!match || !match[1].startsWith(".")) return;
    const target = relative(src, resolve(dirname(file), match[1])).split(sep).join("/");
    if (target.startsWith("..")) return;
    if (forbidden(from, target)) {
      violations.push(`${relative(root, file)}:${index + 1}: ${from} -> ${target}`);
    }
  });
}

if (violations.length) {
  console.error("Boundary violations:");
  for (const violation of violations) console.error("  " + violation);
  process.exit(1);
}
console.log("boundaries ok");
