import { afterEach, expect, test } from "bun:test";
import { linkSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { buildWebBundle } from "@persona/extension/web-bundle";
import { WEB_BUNDLE_FILES_MOST, WEB_BUNDLE_PAGE_BYTES_MOST } from "./wire.ts";

const page = { tier: "static", entry: "index.html" } as const;
const roots: string[] = [];
function output() {
  const root = mkdtempSync(join(tmpdir(), "persona-web-build-"));
  roots.push(root);
  return root;
}
afterEach(() => {
  for (const root of roots.splice(0)) rmSync(root, { recursive: true, force: true });
});

test("a split browser build produces sorted manifest records for the original bytes", async () => {
  const source = output();
  const root = output();
  const assets = join(root, "assets");
  writeFileSync(join(source, "index.js"), `import('./chart.js').then(chart => document.title = chart.title)`);
  writeFileSync(join(source, "chart.js"), `export const title = "${"x".repeat(300_000)}"`);
  const result = await Bun.build({ entrypoints: [join(source, "index.js")], outdir: assets, target: "browser", splitting: true, minify: true });
  expect(result.success).toBe(true);
  expect(result.outputs.some(file => file.kind === "chunk")).toBe(true);
  writeFileSync(join(root, page.entry), `<script type="module" src="./assets/index.js"></script>`);
  writeFileSync(join(assets, "data.json"), `{"title":"☀"}`);
  writeFileSync(join(assets, "ui.woff2"), Uint8Array.of(119, 79, 70, 50, 0, 255));
  const bundle = buildWebBundle(root, page);
  const paths = bundle.files.map(file => file.path);
  expect(paths).toEqual([...paths].sort());
  expect(paths).toHaveLength(result.outputs.length + 3);
  expect(bundle.files.some(file => file.bytes > 256 * 1024)).toBe(true);
  for (const file of bundle.files) {
    const bytes = readFileSync(join(root, file.path));
    expect(file.bytes).toBe(bytes.length);
    expect(file.sha256).toBe(new Bun.CryptoHasher("sha256").update(bytes).digest("hex"));
  }
  expect(buildWebBundle(root, page)).toEqual(bundle);
});

test("the build adapter never follows links or invents an entry", () => {
  const root = output();
  expect(() => buildWebBundle(root, page)).toThrow("Missing");
  writeFileSync(join(root, page.entry), "<main/>");
  expect(() => buildWebBundle(root, { ...page, entry: "../index.html" })).toThrow();
  symlinkSync(output(), join(root, "assets"), "junction");
  expect(() => buildWebBundle(root, page)).toThrow("regular file");
});

test("the build adapter rejects unsupported output and enforces generated page and file limits", () => {
  const root = output();
  const assets = join(root, "assets");
  mkdirSync(assets);
  writeFileSync(join(root, page.entry), " ");
  const binary = join(assets, "app.wasm");
  writeFileSync(binary, "\x00asm");
  expect(() => buildWebBundle(root, page)).toThrow("Unsupported");
  rmSync(binary);
  writeFileSync(join(assets, "app.js"), Buffer.alloc(WEB_BUNDLE_PAGE_BYTES_MOST));
  expect(() => buildWebBundle(root, page)).toThrow("byte limit");
  rmSync(join(assets, "app.js"));
  for (let index = 0; index < WEB_BUNDLE_FILES_MOST; index++) writeFileSync(join(assets, `${index}.js`), "");
  expect(() => buildWebBundle(root, page)).toThrow("Too many");
});

test("the build adapter validates tier, entry, and privileged capability contracts", () => {
  const root = output();
  writeFileSync(join(root, "index.html"), "<main/>");
  writeFileSync(join(root, "app.js"), "export const ok = 1;");

  // Static pages cannot declare privileged actions, queries, or action_metadata.
  expect(() => buildWebBundle(root, { tier: "static", entry: "index.html", allowed_actions: ["save"] })).toThrow();
  expect(() => buildWebBundle(root, { tier: "static", entry: "index.html", allowed_queries: ["list"] })).toThrow();
  expect(() => buildWebBundle(root, { tier: "static", entry: "index.html", action_metadata: { save: { confirm: true } } })).toThrow();

  // Privileged action_metadata must reference declared allowed_actions and valid metadata fields.
  expect(() => buildWebBundle(root, {
    tier: "privileged",
    entry: "index.html",
    allowed_actions: ["save"],
    action_metadata: { delete: { destructive: true } },
  })).toThrow();
  expect(() => buildWebBundle(root, {
    tier: "privileged",
    entry: "index.html",
    allowed_actions: ["save"],
    action_metadata: { save: { verify: "invalid" as "biometric" } },
  })).toThrow();

  // Duplicate or invalid action/query names and unknown manifest fields are rejected.
  expect(() => buildWebBundle(root, {
    tier: "privileged",
    entry: "index.html",
    allowed_actions: ["save", "save"],
  })).toThrow();
  expect(() => buildWebBundle(root, {
    tier: "privileged",
    entry: "index.html",
    allowed_queries: ["bad name!"],
  })).toThrow();
  expect(() => buildWebBundle(root, {
    tier: "invalid" as "static",
    entry: "index.html",
  })).toThrow();
  expect(() => buildWebBundle(root, {
    tier: "static",
    entry: "app.js",
  })).toThrow();
  expect(() => buildWebBundle(root, {
    tier: "privileged",
    entry: "index.html",
    ...({ allowedActions: ["save"] } as Record<string, unknown>),
  })).toThrow();

  // Valid privileged bundle succeeds and snapshots capability collections.
  const actions = ["save", "remove"];
  const queries = ["summary.read"];
  const meta = { remove: { destructive: true, verify: "biometric_or_confirm" as const } };
  const bundle = buildWebBundle(root, {
    tier: "privileged",
    entry: "index.html",
    allowed_actions: actions,
    allowed_queries: queries,
    action_metadata: meta,
  });
  actions.push("mutated");
  expect(bundle.allowed_actions).toEqual(["save", "remove"]);
  expect(bundle.allowed_queries).toEqual(["summary.read"]);
  expect(bundle.action_metadata).toEqual({ remove: { destructive: true, verify: "biometric_or_confirm" } });

  // Hardlinked files and symlinked bundle roots are rejected.
  const outside = output();
  const external = join(outside, "shared.js");
  writeFileSync(external, "export const leaked = 1;");
  linkSync(external, join(root, "hardlink.js"));
  expect(() => buildWebBundle(root, page)).toThrow("regular file");
  rmSync(join(root, "hardlink.js"));
  const rootLink = join(outside, "bundle-link");
  symlinkSync(root, rootLink);
  expect(() => buildWebBundle(rootLink, page)).toThrow("directory");
});
