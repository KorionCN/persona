import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';

const SOURCE_URL = new URL('../entry/src/main/ets/components/ArchivePreviewView.ets', import.meta.url);

function loadArchivePreviewViewClass() {
  const source = readFileSync(SOURCE_URL, 'utf8');
  const start = source.indexOf('export struct ArchivePreviewView {');
  assert.notEqual(start, -1, 'ArchivePreviewView struct must exist');
  const bodyStart = source.indexOf('{', start) + 1;
  const copyStart = source.indexOf('private async copySelectedEntryText()', bodyStart);
  assert.notEqual(copyStart, -1, 'copySelectedEntryText marker must exist');

  let body = source.slice(bodyStart, copyStart);
  // Strip inline @Builder entryDownload(...) { ... } so stripTypeScriptTypes parses pure TS methods.
  const dlBuilderStart = body.indexOf('@Builder entryDownload(');
  if (dlBuilderStart !== -1) {
    const afterBuilder = body.indexOf('private setFilterFocus(', dlBuilderStart);
    assert.notEqual(afterBuilder, -1, 'setFilterFocus marker must exist');
    body = body.slice(0, dlBuilderStart) + body.slice(afterBuilder);
  }
  body = body
    .replace(/@Require\s+/g, '')
    .replace(/@Param\s+/g, '')
    .replace(/@Event\s+/g, '')
    .replace(/@Local\s+/g, '')
    .replace(/@Computed\s+/g, '')
    .replace(/@Monitor\([^)]*\)\s*/g, '');

  const tsWrapped = `class ArchivePreviewView {\n${body}\n}`;
  const jsCode = `${stripTypeScriptTypes(tsWrapped, { mode: 'transform' })}\nreturn ArchivePreviewView;`;

  const env = {
    saves: [],
    previews: [],
    files: new Map(),
    truncates: [],
    writes: [],
    closes: [],
    toasts: [],
    haptics: 0
  };

  const fileIo = {
    OpenMode: { READ_WRITE: 2 },
    async open(uri) {
      if (!env.files.has(uri)) env.files.set(uri, new Uint8Array(0));
      return { fd: uri };
    },
    async truncate(fd, len) {
      env.truncates.push({ fd, len });
      const cur = env.files.get(fd) || new Uint8Array(0);
      const next = new Uint8Array(len);
      next.set(cur.subarray(0, Math.min(cur.length, len)));
      env.files.set(fd, next);
    },
    async write(fd, data) {
      const incoming = new Uint8Array(data);
      const existing = env.files.get(fd) || new Uint8Array(0);
      const outLen = Math.max(existing.length, incoming.length);
      const merged = new Uint8Array(outLen);
      merged.set(existing);
      merged.set(incoming, 0);
      env.files.set(fd, merged);
      env.writes.push({ fd, byteLength: incoming.byteLength });
      return incoming.byteLength;
    },
    async close(fd) {
      env.closes.push(fd);
    }
  };

  const picker = {
    DocumentSaveOptions: class {},
    DocumentViewPicker: class {
      save(options) {
        const d = createDeferred();
        env.saves.push({ options, deferred: d });
        return d.promise;
      }
    }
  };

  const previewDocument = (_ctx, _hubId, bytes, name, mime, isValid) => {
    const d = createDeferred();
    env.previews.push({ bytes, name, mime, isValid, deferred: d });
    return d.promise;
  };

  const factory = new Function(
    'fileIo',
    'picker',
    'previewDocument',
    'canIUse',
    'Haptics',
    'toastCenter',
    'tr',
    'nativeEnvironment',
    'secondaryPlacementLayout',
    'supportsFileArchiveFeature',
    'mapArchiveError',
    'extractArchiveErrorDetails',
    'demoArchiveListing',
    'demoArchiveEntryData',
    'buildArchiveListPath',
    'buildArchiveEntryPath',
    'parseArchiveListResponse',
    'buildArchiveTree',
    'archiveTreeCounts',
    'defaultExpandedPaths',
    'flattenArchiveTree',
    'isArchiveEntryPreviewable',
    'inferArchiveEntryMime',
    'classifyArchiveEntryRenderKind',
    'decodeArchivePreviewText',
    'ARCHIVE_MAX_ENTRY_BYTES',
    'ARCHIVE_ENTRY_DOWNLOAD_MAX',
    jsCode
  );

  const ArchivePreviewView = factory(
    fileIo,
    picker,
    previewDocument,
    () => true,
    { success() { env.haptics++; } },
    { success(msg) { env.toasts.push(msg); } },
    (k) => k,
    { enterTextInput() {}, leaveTextInput() {} },
    () => ({ visibility: new Map() }),
    (features, demo) => demo || (Array.isArray(features) && features.includes('file_archive')),
    (status, code, stage) => ({ status, code, stage, retryable: status === 0, fallbackToDownload: false, detailKey: `err_${code || status}` }),
    (err) => ({ status: err?.status ?? 500, code: err?.code ?? '' }),
    (path, name) => ({ name: name || path, revision: 'demo-rev', maxEntryBytes: 1024 * 1024, entries: [{ path: 'demo.txt', name: 'demo.txt', dir: false, size: 4 }] }),
    () => ({ data: new Uint8Array([1, 2, 3, 4]).buffer, contentType: 'text/plain' }),
    (machine, path, cwd) => `/api/v1/machines/${machine}/archive/list?path=${path}&cwd=${cwd}`,
    (machine, path, entry, cwd, rev) => `/api/v1/machines/${machine}/archive/entry?path=${path}&entry=${entry}&cwd=${cwd}&rev=${rev}`,
    (raw) => raw,
    (entries) => entries || [],
    (roots) => ({ files: roots.length, folders: 0, encrypted: 0, symlinks: 0, totalNodes: roots.length }),
    () => new Set(),
    (roots) => roots || [],
    () => true,
    () => 'text/plain',
    () => 'text',
    (buf) => ({ ok: true, text: new TextDecoder().decode(buf), tooLarge: false }),
    1024 * 1024,
    32 * 1024 * 1024
  );

  return { source, ArchivePreviewView, env };
}

function createDeferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flush(turns = 8) {
  for (let i = 0; i < turns; i++) {
    await Promise.resolve();
  }
}

function createFakeClient(opts = {}) {
  let gen = opts.generation ?? 1;
  let currentScope = opts.scope ?? `${opts.id ?? 'hub-a'}:${opts.manager ?? 'mgr-a'}`;
  const listCalls = [];
  const byteCalls = [];
  return {
    profile: { id: opts.id ?? 'hub-a', hubId: opts.id ?? 'hub-a', manager: opts.manager ?? 'mgr-a' },
    connected: opts.connected ?? true,
    demo: opts.demo ?? false,
    features: opts.features ?? ['file_archive'],
    publicPlacementRead: {},
    listCalls,
    byteCalls,
    scope() { return currentScope; },
    setScope(next) { currentScope = next; },
    connectionGeneration() { return gen; },
    bumpGeneration() { gen++; return gen; },
    owns(g, s) { return g === gen && s === currentScope; },
    repo() {
      return {
        call: (path, method = 'GET', body = {}, op = '', admit) => {
          const d = createDeferred();
          listCalls.push({ path, method, body, op, admit, deferred: d });
          return d.promise;
        },
        transport: {
          requestBytes: (url, method) => {
            const d = createDeferred();
            byteCalls.push({ url, method, deferred: d });
            return d.promise;
          }
        }
      };
    }
  };
}

function mulberry32(seed) {
  let t = seed >>> 0;
  return () => {
    t = (t + 0x6d2b79f5) >>> 0;
    let r = Math.imul(t ^ (t >>> 15), 1 | t);
    r ^= r + Math.imul(r ^ (r >>> 7), 61 | r);
    return ((r ^ (r >>> 14)) >>> 0) / 4294967296;
  };
}

test('downloadSingleEntry truncates existing larger destination file before writing so trailing bytes are not left behind', async () => {
  const { ArchivePreviewView, env } = loadArchivePreviewViewClass();
  const hub = createFakeClient();
  const view = new ArchivePreviewView();
  view.model = hub;
  view.machineId = 'm-1';
  view.cwd = '/work';
  view.filePath = '/work/bundle.zip';
  view.active = true;
  view.getUIContext = () => ({ getHostContext: () => ({ host: true }) });

  view.aboutToAppear();
  const entry = { path: 'note.txt', name: 'note.txt', dir: false, size: 5 };
  hub.listCalls[0].deferred.resolve({ name: 'bundle.zip', revision: 'rev-1', maxEntryBytes: 1024, entries: [entry] });
  await flush();

  view.selectedEntry = entry;
  view.entryBytes = new TextEncoder().encode('hello').buffer;

  // Pre-populate destination with 40 bytes of stale data.
  const destUri = 'file:///docs/note.txt';
  env.files.set(destUri, new TextEncoder().encode('X'.repeat(40)));

  const savePromise = view.downloadSingleEntry(entry);
  assert.equal(env.saves.length, 1);
  env.saves[0].deferred.resolve([destUri]);
  await savePromise;

  assert.equal(env.truncates.length, 1, 'downloadSingleEntry must truncate destination fd to 0 before writing');
  assert.deepEqual(env.truncates[0], { fd: destUri, len: 0 });
  assert.equal(new TextDecoder().decode(env.files.get(destUri)), 'hello', 'overwritten file must not retain stale trailing bytes');
});

test('actionTicket fences actionBusy across archive switches so stale download/preview never clobbers a newer action', async () => {
  const { ArchivePreviewView, env } = loadArchivePreviewViewClass();
  const hubA = createFakeClient({ id: 'hub-a' });
  const hubB = createFakeClient({ id: 'hub-b' });
  const view = new ArchivePreviewView();
  view.model = hubA;
  view.machineId = 'm-1';
  view.cwd = '/work';
  view.filePath = '/work/a.zip';
  view.active = true;
  view.getUIContext = () => ({ getHostContext: () => ({ host: true }) });

  view.aboutToAppear();
  const entryA = { path: 'a.txt', name: 'a.txt', dir: false, size: 4 };
  hubA.listCalls[0].deferred.resolve({ name: 'a.zip', revision: 'rev-a', maxEntryBytes: 1024, entries: [entryA] });
  await flush();
  view.selectedEntry = entryA;
  view.entryBytes = new Uint8Array([1, 2, 3, 4]).buffer;

  // Start saving entryA (DocumentViewPicker stays open).
  const firstSave = view.downloadSingleEntry(entryA);
  assert.equal(view.actionBusy, true);
  assert.equal(env.saves.length, 1);

  // Switch Hub -> must clear actionBusy so Hub B actions are not stuck disabled, and reload archive.
  view.model = hubB;
  assert.equal(typeof view.modelContextChanged, 'function', 'modelContextChanged monitor handler must exist');
  view.modelContextChanged();
  assert.equal(view.actionBusy, false, 'Hub switch must release abandoned actionBusy');

  const entryB = { path: 'b.txt', name: 'b.txt', dir: false, size: 4 };
  hubB.listCalls[0].deferred.resolve({ name: 'b.zip', revision: 'rev-b', maxEntryBytes: 1024, entries: [entryB] });
  await flush();
  view.selectedEntry = entryB;
  view.entryBytes = new Uint8Array([5, 6, 7, 8]).buffer;

  // Start external preview on Hub B while Hub A's old save dialog is still pending.
  const secondAction = view.openSelectedEntryExternal();
  assert.equal(view.actionBusy, true);
  assert.equal(env.previews.length, 1);

  // Now Hub A's abandoned save settles: MUST NOT clear Hub B's actionBusy!
  env.saves[0].deferred.resolve([]);
  await firstSave;
  assert.equal(view.actionBusy, true, 'stale downloadSingleEntry finally must not clear newer actionBusy');

  // Reject stale Hub A preview or complete Hub B preview cleanly.
  env.previews[0].deferred.resolve();
  await secondAction;
  assert.equal(view.actionBusy, false);
});

test('loadArchive passes admit predicate, observes model/profile/demo/features, and fences cwd/owner in isListValid and isEntryValid', async () => {
  const { source, ArchivePreviewView } = loadArchivePreviewViewClass();
  assert.match(
    source,
    /@Monitor\([^)]*'model'[^)]*'model\.profile'[^)]*'model\.demo'[^)]*'model\.features'[^)]*\)/,
    'ArchivePreviewView must monitor model, model.profile, model.demo, and model.features'
  );
  assert.equal(/JSON\.stringify/.test(source), false, 'ArchivePreviewView must not use JSON.stringify');

  const hub = createFakeClient({ id: 'hub-a' });
  const view = new ArchivePreviewView();
  view.model = hub;
  view.machineId = 'm-1';
  view.cwd = '/dir-1';
  view.filePath = 'rel.zip';
  view.active = true;
  view.getUIContext = () => ({ getHostContext: () => ({ host: true }) });

  view.aboutToAppear();
  assert.equal(hub.listCalls.length, 1);
  assert.equal(typeof hub.listCalls[0].admit, 'function', 'loadArchive must pass admit predicate to repo().call()');
  assert.equal(hub.listCalls[0].admit(), true);

  // Changing cwd with same relative filePath must invalidate admit & stale list response.
  view.cwd = '/dir-2';
  assert.equal(hub.listCalls[0].admit(), false, 'admit must become false when cwd changes');
  hub.listCalls[0].deferred.resolve({ name: 'old.zip', revision: 'rev-old', maxEntryBytes: 1024, entries: [{ path: 'old.txt', name: 'old.txt', dir: false, size: 1 }] });
  await flush();
  assert.equal(view.listing, undefined, 'stale list response for old cwd must be discarded');
});

test('40-seed deterministic interleaving: Hub switches, cwd changes, generation bumps, list/entry loads, downloads, external previews, and unmount', async () => {
  const { ArchivePreviewView, env } = loadArchivePreviewViewClass();

  for (let seed = 1; seed <= 40; seed++) {
    const rng = mulberry32(seed);
    env.saves.length = 0;
    env.previews.length = 0;
    env.files.clear();

    const hubs = [
      createFakeClient({ id: 'hub-1', manager: 'mgr-1' }),
      createFakeClient({ id: 'hub-2', manager: 'mgr-2' })
    ];
    const view = new ArchivePreviewView();
    view.model = hubs[0];
    view.machineId = 'm-1';
    view.cwd = '/w1';
    view.filePath = 'bundle.zip';
    view.active = true;
    view.getUIContext = () => ({ getHostContext: () => ({ host: true }) });
    view.aboutToAppear();

    const pendingLists = [];
    const pendingBytes = [];
    const harvest = () => {
      for (const h of hubs) {
        while (h.listCalls.length) pendingLists.push({ hub: h, call: h.listCalls.shift() });
        while (h.byteCalls.length) pendingBytes.push({ hub: h, call: h.byteCalls.shift() });
      }
    };

    for (let step = 0; step < 30; step++) {
      harvest();
      const r = rng();
      if (r < 0.14 && view.visible) {
        view.model = hubs[rng() < 0.5 ? 0 : 1];
        view.model.demo = rng() < 0.15;
        view.modelContextChanged();
      } else if (r < 0.24 && view.visible) {
        view.cwd = rng() < 0.5 ? '/w1' : '/w2';
        view.sourceChanged();
      } else if (r < 0.34) {
        view.model.bumpGeneration();
      } else if (r < 0.44 && view.visible && view.listing?.entries?.length) {
        void view.openEntryPreview(view.listing.entries[0]);
      } else if (r < 0.54 && view.visible && view.selectedEntry) {
        if (rng() < 0.5) void view.downloadSingleEntry(view.selectedEntry);
        else void view.openSelectedEntryExternal();
      } else if (r < 0.60 && view.visible && step > 20) {
        view.aboutToDisappear();
      } else {
        if (pendingLists.length > 0 && rng() < 0.45) {
          const item = pendingLists.shift();
          if (rng() < 0.2) item.call.deferred.reject(new Error('list err'));
          else item.call.deferred.resolve({
            name: `${item.hub.profile.id}.zip`,
            revision: `rev-${item.hub.profile.id}-${step}`,
            maxEntryBytes: 1024,
            entries: [{ path: `${item.hub.profile.id}.txt`, name: `${item.hub.profile.id}.txt`, dir: false, size: 4 }]
          });
        } else if (pendingBytes.length > 0 && rng() < 0.5) {
          const item = pendingBytes.shift();
          if (rng() < 0.2) item.call.deferred.reject(new Error('bytes err'));
          else item.call.deferred.resolve({ data: new TextEncoder().encode(item.hub.profile.id).buffer, contentType: 'text/plain' });
        } else if (env.saves.length > 0 && rng() < 0.5) {
          const s = env.saves.shift();
          s.deferred.resolve(rng() < 0.5 ? ['file:///out.txt'] : []);
        } else if (env.previews.length > 0) {
          const p = env.previews.shift();
          if (rng() < 0.2) p.deferred.reject(new Error('preview err'));
          else p.deferred.resolve();
        }
      }
      await flush(4);
      harvest();

      if (!view.visible) {
        assert.equal(view.actionBusy, false, `seed=${seed}: unmounted must not be actionBusy`);
      } else if (view.listing && !view.model.demo) {
        assert.equal(
          view.listing.name,
          `${view.model.profile.id}.zip`,
          `seed=${seed}: cross-Hub archive listing leak`
        );
      }
    }

    // Drain remaining operations cleanly.
    let guard = 0;
    while (guard++ < 100 && (pendingLists.length || pendingBytes.length || env.saves.length || env.previews.length)) {
      harvest();
      if (pendingLists.length) pendingLists.shift().call.deferred.reject(new Error('drain'));
      if (pendingBytes.length) pendingBytes.shift().call.deferred.reject(new Error('drain'));
      if (env.saves.length) env.saves.shift().deferred.resolve([]);
      if (env.previews.length) env.previews.shift().deferred.resolve();
      await flush(3);
      harvest();
    }
    assert.equal(view.actionBusy, false, `seed=${seed}: actionBusy must never stay deadlocked after drain`);
    assert.equal(view.loading, false, `seed=${seed}: loading must never stay deadlocked after drain`);
    assert.equal(view.entryLoading, false, `seed=${seed}: entryLoading must never stay deadlocked after drain`);
  }
});
