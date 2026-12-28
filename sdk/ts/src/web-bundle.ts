import { createHash } from "node:crypto";
import { closeSync, constants, fstatSync, lstatSync, openSync, readdirSync, readFileSync } from "node:fs";
import { join, resolve } from "node:path";
import {
  WEB_BUNDLE_FILES_MOST,
  WEB_BUNDLE_FILE_BYTES_MOST,
  WEB_BUNDLE_PAGE_BYTES_MOST,
  WEB_BUNDLE_TIERS,
  WEB_BUNDLE_VERIFICATIONS,
  type WebBundle,
  type WebBundleActionMetadata,
} from "./wire.ts";

const WEB_BUNDLE_PATH_RE = /^[A-Za-z0-9_.~-]*[A-Za-z0-9_~-](?:\/[A-Za-z0-9_.~-]*[A-Za-z0-9_~-])*$/;
const WEB_BUNDLE_NAME_RE = /^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/;
const PAGE_KEYS = new Set(["tier", "entry", "allowed_actions", "allowed_queries", "action_metadata"]);
const ACTION_META_KEYS = new Set(["confirm", "destructive", "verify"]);

function validateNames(field: string, values: unknown): string[] {
  if (!Array.isArray(values)) throw new Error(`Invalid Web bundle ${field}`);
  const seen = new Set<string>();
  const out: string[] = [];
  for (const name of values) {
    if (typeof name !== "string" || !WEB_BUNDLE_NAME_RE.test(name) || seen.has(name)) {
      throw new Error(`Invalid or duplicate Web bundle ${field} entry: ${String(name)}`);
    }
    seen.add(name);
    out.push(name);
  }
  return out;
}

function validatePage(page: Omit<WebBundle, "files">): Omit<WebBundle, "files"> {
  if (!page || typeof page !== "object" || Array.isArray(page)) {
    throw new Error("Expected a Web bundle declaration");
  }
  for (const key of Object.keys(page)) {
    if (!PAGE_KEYS.has(key)) throw new Error(`Unsupported Web bundle field: ${key}`);
  }
  if (!WEB_BUNDLE_TIERS.includes(page.tier)) {
    throw new Error(`Unsupported Web bundle tier: ${String(page.tier)}`);
  }
  if (typeof page.entry !== "string" || !WEB_BUNDLE_PATH_RE.test(page.entry) || !/\.html?$/i.test(page.entry)) {
    throw new Error(`Invalid Web bundle entry: ${String(page.entry)}`);
  }
  if (page.tier === "static") {
    if (page.allowed_actions !== undefined || page.allowed_queries !== undefined || page.action_metadata !== undefined) {
      throw new Error("Static Web bundle cannot declare allowed_actions, allowed_queries, or action_metadata");
    }
    return { tier: page.tier, entry: page.entry };
  }
  const normalized: Omit<WebBundle, "files"> = { tier: page.tier, entry: page.entry };
  const allowedActions = page.allowed_actions !== undefined ? validateNames("allowed_actions", page.allowed_actions) : undefined;
  if (allowedActions !== undefined) normalized.allowed_actions = allowedActions;
  if (page.allowed_queries !== undefined) normalized.allowed_queries = validateNames("allowed_queries", page.allowed_queries);
  if (page.action_metadata !== undefined) {
    if (!page.action_metadata || typeof page.action_metadata !== "object" || Array.isArray(page.action_metadata)) {
      throw new Error("Invalid Web bundle action_metadata");
    }
    const declared = new Set(allowedActions ?? []);
    const metadata: Record<string, WebBundleActionMetadata> = {};
    for (const [action, raw] of Object.entries(page.action_metadata)) {
      if (!declared.has(action)) {
        throw new Error(`Web bundle action_metadata references undeclared action: ${action}`);
      }
      if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
        throw new Error(`Invalid Web bundle action_metadata for ${action}`);
      }
      for (const key of Object.keys(raw)) {
        if (!ACTION_META_KEYS.has(key)) throw new Error(`Unsupported Web bundle action_metadata field: ${key}`);
      }
      const entry: WebBundleActionMetadata = {};
      if (raw.confirm !== undefined) {
        if (typeof raw.confirm !== "boolean") throw new Error(`Invalid Web bundle confirm flag for ${action}`);
        entry.confirm = raw.confirm;
      }
      if (raw.destructive !== undefined) {
        if (typeof raw.destructive !== "boolean") throw new Error(`Invalid Web bundle destructive flag for ${action}`);
        entry.destructive = raw.destructive;
      }
      if (raw.verify !== undefined) {
        if (typeof raw.verify !== "string" || !WEB_BUNDLE_VERIFICATIONS.includes(raw.verify)) {
          throw new Error(`Invalid Web bundle verify policy for ${action}: ${String(raw.verify)}`);
        }
        entry.verify = raw.verify;
      }
      metadata[action] = entry;
    }
    normalized.action_metadata = metadata;
  }
  return normalized;
}

export function buildWebBundle(directory: string, page: Omit<WebBundle, "files">): WebBundle {
  const normalizedPage = validatePage(page);
  const root = resolve(directory);
  if (!lstatSync(root).isDirectory()) throw new Error("Expected a Web bundle output directory");
  const files: WebBundle["files"] = [];
  let total = 0;
  function visit(prefix: string) {
    const names = new Set<string>();
    for (const name of readdirSync(join(root, prefix))) {
      const path = prefix + name;
      if (!/^[A-Za-z0-9_.~-]*[A-Za-z0-9_~-]$/.test(name) || names.has(name.toLowerCase())) {
        throw new Error(`Invalid or aliased Web bundle path: ${path}`);
      }
      names.add(name.toLowerCase());
      const source = join(root, path);
      const stat = lstatSync(source);
      if (stat.isDirectory()) {
        visit(path + "/");
        continue;
      }
      if (!stat.isFile() || stat.nlink !== 1) throw new Error(`Expected an unlinked regular file: ${path}`);
      if (path === normalizedPage.entry ? !/\.html?$/i.test(path) : !/\.(?:m?js|css|png|jpe?g|webp|gif|avif|svg|woff2?|json)$/i.test(path)) {
        throw new Error(`Unsupported Web bundle file: ${path}`);
      }
      if (files.length >= WEB_BUNDLE_FILES_MOST) throw new Error("Too many Web bundle files");
      if (stat.size > WEB_BUNDLE_FILE_BYTES_MOST || total + stat.size > WEB_BUNDLE_PAGE_BYTES_MOST) {
        throw new Error(`Web bundle exceeds its byte limit at ${path}`);
      }
      const fd = openSync(source, constants.O_RDONLY | (constants.O_NOFOLLOW ?? 0));
      let bytes: Buffer;
      try {
        const opened = fstatSync(fd);
        if (!opened.isFile() || opened.nlink !== 1 || opened.dev !== stat.dev || opened.ino !== stat.ino) {
          throw new Error(`Expected an unlinked regular file: ${path}`);
        }
        if (opened.size !== stat.size) throw new Error(`Web bundle file changed during build: ${path}`);
        bytes = readFileSync(fd);
        if (bytes.length !== opened.size) throw new Error(`Web bundle file changed during build: ${path}`);
      } finally {
        closeSync(fd);
      }
      total += bytes.length;
      files.push({ path, bytes: bytes.length, sha256: createHash("sha256").update(bytes).digest("hex") });
    }
  }
  visit("");
  if (!files.some(file => file.path === normalizedPage.entry)) throw new Error(`Missing Web bundle entry: ${normalizedPage.entry}`);
  files.sort((left, right) => left.path < right.path ? -1 : left.path > right.path ? 1 : 0);
  return { ...normalizedPage, files };
}
