#!/usr/bin/env node
// Enforces the rule that deployment values never enter the repository.
//
// The patterns are structural, never a list of the operator's actual values:
// service-token client ids, 64-hex audiences, production .dev hosts, real mail
// addresses, Windows paths, and ids in documentation (tests may use synthetic
// ids and Windows paths).
import { readdirSync, readFileSync } from "node:fs";
import { extname, join, relative, sep } from "node:path";

const root = process.cwd();
const skip = new Set([".git", "node_modules", ".cloudflare", ".wrangler", "dist", "build", ".deploy"]);
const text = new Set([".md", ".ts", ".tsx", ".js", ".mjs", ".go", ".toml", ".json", ".yaml", ".yml", ".ps1", ".sh", ""]);

function walk(dir) {
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    if (skip.has(entry.name)) return [];
    const path = join(dir, entry.name);
    return entry.isDirectory() ? walk(path) : [path];
  });
}

const BS = String.fromCharCode(92);
const isTest = (path) => /(^|\/)(test|tests|__tests__)(\/|$)/.test(path) ||
  /_test\.go$/.test(path) || /\.spec\.ts$/.test(path) ||
  /(^|\/)vitest\.config\.ts$/.test(path);
const windowsSeparator = new RegExp(`%(LOCALAPPDATA|APPDATA|USERPROFILE)%${BS}${BS}`);
const windowsAbsolute = new RegExp(`[A-Za-z]:${BS}${BS}[A-Za-z0-9_.]`);
const patterns = [
  [/\b[0-9a-f]{32}\.access\b/, "service-token client id", true],
  [/\b[0-9a-f]{64}\b/, "64-hex audience or digest", true],
  [/https?:\/\/[a-z0-9.-]+\.dev\b/, "production .dev host", false],
  [windowsSeparator, "Windows path separator", true],
  [windowsAbsolute, "Windows absolute path", true],
  [/@gmail\.[a-z]+/i, "real mail address", false],
  [/@muse\.[a-z]+/i, "real mail address", false],
];
const docId = /\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b/i;
const teamDomain = /[a-z0-9-]+\.cloudflareaccess\.com/;

const violations = [];
for (const file of walk(root)) {
  if (!text.has(extname(file).toLowerCase())) continue;
  const path = relative(root, file).split(sep).join("/");
  if (path === "scripts/check-values.mjs") continue;
  const lines = readFileSync(file, "utf8").split(/\r?\n/);
  const test = isTest(path);
  lines.forEach((line, index) => {
    for (const [pattern, label, testsExempt] of patterns) {
      if (test && testsExempt) continue;
      if (pattern.test(line)) violations.push(`${path}:${index + 1}: ${label}`);
    }
    if (!test && extname(file).toLowerCase() === ".md" && docId.test(line)) {
      violations.push(`${path}:${index + 1}: id in documentation`);
    }
    if (!test && teamDomain.test(line)) {
      violations.push(`${path}:${index + 1}: concrete Access team domain`);
    }
  });
}

if (violations.length) {
  console.error("Deployment values in the repository:");
  for (const violation of violations) console.error("  " + violation);
  process.exit(1);
}
console.log("values ok");
