import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';

const SOURCE_URL = new URL('../entry/src/main/ets/components/HealthWorkspacePage.ets', import.meta.url);

function loadHealthWorkspacePageClass() {
  const source = readFileSync(SOURCE_URL, 'utf8');
  const start = source.indexOf('export struct HealthWorkspacePage {');
  assert.notEqual(start, -1, 'HealthWorkspacePage struct must exist');
  const bodyStart = source.indexOf('{', start) + 1;
  const builderStart = source.indexOf('@Builder private memoryDeleteButton(', bodyStart);
  assert.notEqual(builderStart, -1, 'memoryDeleteButton builder must exist');

  let body = source.slice(bodyStart, builderStart);
  // Remove the inline @Builder reportUploadMenu() { ... } block so stripTypeScriptTypes parses pure TS methods.
  const menuStart = body.indexOf('@Builder reportUploadMenu()');
  if (menuStart !== -1) {
    const afterMenu = body.indexOf('private pickerOwner(', menuStart);
    assert.notEqual(afterMenu, -1, 'pickerOwner marker must exist');
    body = body.slice(0, menuStart) + body.slice(afterMenu);
  }
  body = body
    .replace(/@Require\s+/g, '')
    .replace(/@Param\s+/g, '')
    .replace(/@Event\s+/g, '')
    .replace(/@Local\s+/g, '')
    .replace(/@Computed\s+/g, '')
    .replace(/@Monitor\([^)]*\)\s*/g, '');

  const tsWrapped = `class HealthWorkspacePage {\n${body}\n}`;
  const jsCode = `${stripTypeScriptTypes(tsWrapped, { mode: 'transform' })}\nreturn HealthWorkspacePage;`;

  const env = {
    hapticTaps: 0,
    hapticSuccesses: 0,
    pickerSelects: [],
    photoSelects: [],
    readFiles: new Map(),
    assetsByUri: new Map(),
    helperReleases: 0,
    dialogs: []
  };

  class HealthPickedReport {
    constructor(name, bytes) {
      this.name = name;
      this.bytes = bytes;
    }
  }

  class HealthWorkspace {
    constructor() {
      this.busy = false;
      this.conversations = [];
      this.reports = [];
      this.memories = [];
      this.selectedMemory = undefined;
      this.memoryDraft = '';
      this.openCalls = [];
      this.refreshCalls = [];
      this.uploadCalls = [];
      this.startCalls = [];
      this.saveCalls = [];
      this.appendedPaths = [];
      this.hideCalls = 0;
      this.intake = { closeCalls: 0, close() { this.closeCalls++; } };
    }
    memoryEntries() { return this.memories; }
    canUploadReports() { return true; }
    canEditMemory() { return true; }
    canSaveMemory() { return true; }
    isHealthConversation(row) { return Boolean(row && row.kind === 'health_chat'); }
    open(model) {
      const d = createDeferred();
      this.openCalls.push({ model, deferred: d });
      return d.promise;
    }
    hide() { this.hideCalls++; }
    refresh() {
      const d = createDeferred();
      this.refreshCalls.push({ deferred: d });
      return d.promise;
    }
    uploadReport(name, bytes) {
      const d = createDeferred();
      this.uploadCalls.push({ name, bytes, deferred: d });
      return d.promise;
    }
    appendReportPath(path) {
      this.appendedPaths.push(path);
      return true;
    }
    startConversation(text) {
      const d = createDeferred();
      this.startCalls.push({ text, deferred: d });
      return d.promise;
    }
    saveMemory() {
      const d = createDeferred();
      this.saveCalls.push({ target: this.selectedMemory?.name, deferred: d });
      return d.promise;
    }
    deleteMemory() { return Promise.resolve(true); }
    deleteReport() { return Promise.resolve(true); }
    openReport(r) { return r?.row; }
    openMemory(m) { this.selectedMemory = m; }
  }

  const picker = {
    DocumentSelectOptions: class {},
    DocumentViewPicker: class {
      select(options) {
        const d = createDeferred();
        env.pickerSelects.push({ options, deferred: d });
        return d.promise;
      }
    }
  };

  const photoAccessHelper = {
    PhotoSelectOptions: class {},
    PhotoViewMIMETypes: { IMAGE_TYPE: 'image' },
    PhotoType: { IMAGE: 1 },
    PhotoViewPicker: class {
      select(options) {
        const d = createDeferred();
        env.photoSelects.push({ options, deferred: d });
        return d.promise;
      }
    },
    getPhotoAccessHelper() {
      return {
        async getAssets() {
          return {
            getCount: () => 1,
            async getFirstObject() {
              const first = [...env.assetsByUri.values()][0];
              return first;
            },
            close() {}
          };
        },
        async release() {
          env.helperReleases++;
        }
      };
    }
  };

  const dataSharePredicates = {
    DataSharePredicates: class {
      equalTo() { return this; }
    }
  };

  const fileIo = {
    OpenMode: { READ_ONLY: 0 },
    async stat(uri) {
      const data = env.readFiles.get(uri);
      if (!data) throw new Error('missing');
      return { size: data.byteLength };
    },
    async open(uri) {
      return { fd: uri };
    },
    async read(fd, buf) {
      const data = env.readFiles.get(fd);
      const src = new Uint8Array(data);
      new Uint8Array(buf).set(src.subarray(0, buf.byteLength));
      return Math.min(src.byteLength, buf.byteLength);
    },
    async close() {}
  };

  const factory = new Function(
    'HealthWorkspace',
    'HealthPickedReport',
    'HEALTH_REPORT_LIMIT',
    'HEALTH_REPORT_SELECTION_LIMIT',
    'reconcileBoundRows',
    'Haptics',
    'tr',
    'picker',
    'photoAccessHelper',
    'dataSharePredicates',
    'fileIo',
    'nativeEnvironment',
    'Tokens',
    'workspaceGridColumns',
    'workspaceHorizontalPadding',
    jsCode
  );

  const HealthWorkspacePage = factory(
    HealthWorkspace,
    HealthPickedReport,
    32 * 1024 * 1024,
    8,
    (_prev, rows) => rows.map((r, i) => ({ key: String(i), value: r })),
    {
      tap() { env.hapticTaps++; },
      success() { env.hapticSuccesses++; }
    },
    (k) => k,
    picker,
    photoAccessHelper,
    dataSharePredicates,
    fileIo,
    { isCompactSlab: false, fontScale: 1, dark: false },
    { isCompactWidth: () => false },
    () => 1,
    () => 16
  );

  return { source, HealthWorkspacePage, env };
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
  return {
    profile: { id: opts.id ?? 'hub-a', manager: opts.manager ?? 'mgr-a' },
    connected: opts.connected ?? true,
    demo: opts.demo ?? false,
    features: opts.features ?? [],
    scope() { return currentScope; },
    setScope(next) { currentScope = next; },
    connectionGeneration() { return gen; },
    bumpGeneration() { gen++; return gen; },
    owns(g, s) { return g === gen && s === currentScope; }
  };
}

function attachUIContext(page, env) {
  page.getUIContext = () => ({
    getHostContext: () => ({ host: true }),
    showAlertDialog: (cfg) => { env.dialogs.push(cfg); }
  });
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

test('pickReportDocuments/pickReportPhotos never deadlock pickerBusy on scope/model drift and block overlapping pickers', async () => {
  const { HealthWorkspacePage, env } = loadHealthWorkspacePageClass();
  const hubA = createFakeClient({ id: 'hub-a', manager: 'mgr-a' });
  const hubB = createFakeClient({ id: 'hub-b', manager: 'mgr-b' });
  const page = new HealthWorkspacePage();
  attachUIContext(page, env);
  page.model = hubA;
  page.aboutToAppear();

  // Start document picker.
  const firstPick = page.pickReportDocuments();
  assert.equal(page.pickerBusy, true);
  assert.equal(env.pickerSelects.length, 1);

  // Overlapping pick attempt while busy must be rejected immediately.
  const dupDoc = page.pickReportDocuments();
  const dupPhoto = page.pickReportPhotos();
  await flush();
  assert.equal(env.pickerSelects.length, 1, 'overlapping DocumentViewPicker must be blocked');
  assert.equal(env.photoSelects.length, 0, 'overlapping PhotoViewPicker must be blocked');
  await dupDoc;
  await dupPhoto;

  // Model reference or scope changes without profileChanged() firing -> pickerCurrent turns false.
  page.model = hubB;
  env.pickerSelects[0].deferred.resolve([]);
  await firstPick;

  assert.equal(page.pickerBusy, false, 'pickerBusy must clear in finally even when scope/model drifted');
});

test('send() fences Hub/generation switches so stale startConversation never navigates into old Hub chat', async () => {
  const { HealthWorkspacePage, env } = loadHealthWorkspacePageClass();
  const hubA = createFakeClient({ id: 'hub-a', manager: 'mgr-a' });
  const hubB = createFakeClient({ id: 'hub-b', manager: 'mgr-b' });
  const openedChats = [];
  const page = new HealthWorkspacePage();
  attachUIContext(page, env);
  page.model = hubA;
  page.onChat = (row) => openedChats.push(row);
  page.aboutToAppear();

  page.send('check my lab results');
  assert.equal(page.workspace.startCalls.length, 1);

  // Switch Hub before startConversation resolves.
  page.model = hubB;
  page.profileChanged();

  page.workspace.startCalls[0].deferred.resolve({ id: 'chat-from-hub-a', kind: 'health_chat' });
  await flush();

  assert.deepEqual(openedChats, [], 'stale startConversation from Hub A must not call onChat on Hub B');
});

test('saveSelectedMemory and triggerRefresh fence concurrent switches, and profileChanged observes model/model.demo and resets editingMemory', async () => {
  const { source, HealthWorkspacePage, env } = loadHealthWorkspacePageClass();
  assert.match(source, /@Monitor\([^)]*'model'[^)]*'model\.profile'[^)]*'model\.demo'[^)]*\)/, 'profileChanged must monitor model, model.profile, and model.demo');

  const hubA = createFakeClient({ id: 'hub-a', manager: 'mgr-a' });
  const hubB = createFakeClient({ id: 'hub-b', manager: 'mgr-b' });
  const page = new HealthWorkspacePage();
  attachUIContext(page, env);
  page.model = hubA;
  page.aboutToAppear();

  // Edit memory file A and start save.
  const fileA = { name: 'allergies.md' };
  const fileB = { name: 'meds.md' };
  page.workspace.selectedMemory = fileA;
  page.editingMemory = true;
  assert.equal(typeof page.saveSelectedMemory, 'function', 'saveSelectedMemory helper must exist');
  page.saveSelectedMemory();
  assert.equal(page.workspace.saveCalls.length, 1);

  // Before save A finishes, user switches to file B and enters edit mode.
  page.workspace.selectedMemory = fileB;
  page.editingMemory = true;
  page.workspace.saveCalls[0].deferred.resolve(true);
  await flush();

  assert.equal(page.editingMemory, true, 'stale save completion for file A must not close editor on file B');
  assert.equal(env.hapticSuccesses, 0, 'stale save completion must not fire success haptic');

  // Pull-to-refresh fencing: stale refresh must not clear a newer refresh spinner.
  assert.equal(typeof page.triggerRefresh, 'function', 'triggerRefresh helper must exist');
  page.triggerRefresh();
  assert.equal(page.refreshing, true);
  assert.equal(page.workspace.refreshCalls.length, 1);

  page.model = hubB;
  page.profileChanged();
  assert.equal(page.editingMemory, false, 'profileChanged must exit editingMemory');
  assert.equal(page.refreshing, false, 'profileChanged must reset refreshing');

  page.triggerRefresh();
  assert.equal(page.refreshing, true);
  assert.equal(page.workspace.refreshCalls.length, 2);

  // Stale Hub A refresh resolves while Hub B refresh is still running.
  page.workspace.refreshCalls[0].deferred.resolve();
  await flush();
  assert.equal(page.refreshing, true, 'stale Hub A refresh must not clear Hub B refreshing spinner');

  page.workspace.refreshCalls[1].deferred.resolve();
  await flush();
  assert.equal(page.refreshing, false);
});

test('40-seed deterministic interleaving: Hub switches, silent generation drift, pickers, send, memory save, refresh, and unmount', async () => {
  const { HealthWorkspacePage, env } = loadHealthWorkspacePageClass();

  for (let seed = 1; seed <= 40; seed++) {
    const rng = mulberry32(seed);
    env.pickerSelects.length = 0;
    env.photoSelects.length = 0;
    env.readFiles.clear();
    env.readFiles.set('file://report.pdf', new Uint8Array([1, 2, 3, 4]).buffer);

    const hubs = [
      createFakeClient({ id: 'hub-1', manager: 'mgr-1' }),
      createFakeClient({ id: 'hub-2', manager: 'mgr-2' })
    ];
    const openedChats = [];
    const page = new HealthWorkspacePage();
    attachUIContext(page, env);
    page.model = hubs[0];
    page.onChat = (row) => openedChats.push({ row, currentHub: page.model.profile.id });
    page.aboutToAppear();

    const pendingPickers = [];
    const pendingUploads = [];
    const pendingStarts = [];
    const pendingSaves = [];
    const pendingRefreshes = [];

    const harvest = () => {
      while (env.pickerSelects.length) pendingPickers.push(env.pickerSelects.shift());
      while (page.workspace.uploadCalls.length) pendingUploads.push(page.workspace.uploadCalls.shift());
      while (page.workspace.startCalls.length) pendingStarts.push({ hubId: page.model.profile.id, call: page.workspace.startCalls.shift() });
      while (page.workspace.saveCalls.length) pendingSaves.push(page.workspace.saveCalls.shift());
      while (page.workspace.refreshCalls.length) pendingRefreshes.push(page.workspace.refreshCalls.shift());
    };

    for (let step = 0; step < 30; step++) {
      harvest();
      const r = rng();
      if (r < 0.14 && page.active) {
        const nextHub = hubs[rng() < 0.5 ? 0 : 1];
        page.model = nextHub;
        nextHub.connected = rng() > 0.15;
        nextHub.demo = rng() < 0.15;
        page.profileChanged();
      } else if (r < 0.24) {
        page.model.bumpGeneration();
      } else if (r < 0.34 && page.active) {
        void page.pickReportDocuments();
      } else if (r < 0.44 && page.active) {
        page.send('checkup question');
      } else if (r < 0.54 && page.active) {
        page.workspace.selectedMemory = { name: rng() < 0.5 ? 'a.md' : 'b.md' };
        page.editingMemory = true;
        page.saveSelectedMemory();
      } else if (r < 0.62 && page.active) {
        page.triggerRefresh();
      } else if (r < 0.68 && page.active && step > 20) {
        page.aboutToDisappear();
      } else {
        // Resolve one pending async op at random
        if (pendingPickers.length > 0 && rng() < 0.4) {
          const p = pendingPickers.shift();
          if (rng() < 0.25) p.deferred.reject(new Error('cancelled'));
          else p.deferred.resolve(rng() < 0.6 ? ['file://report.pdf'] : []);
        } else if (pendingUploads.length > 0 && rng() < 0.5) {
          const u = pendingUploads.shift();
          if (rng() < 0.2) u.deferred.reject(new Error('upload failed'));
          else u.deferred.resolve('/health/reports/r.pdf');
        } else if (pendingStarts.length > 0 && rng() < 0.5) {
          const s = pendingStarts.shift();
          s.call.deferred.resolve({ id: `chat-${s.hubId}`, hubId: s.hubId, kind: 'health_chat' });
        } else if (pendingSaves.length > 0 && rng() < 0.5) {
          pendingSaves.shift().deferred.resolve(true);
        } else if (pendingRefreshes.length > 0) {
          pendingRefreshes.shift().deferred.resolve();
        }
      }
      await flush(4);
      harvest();

      for (const opened of openedChats) {
        assert.equal(opened.row.hubId, opened.currentHub, `seed=${seed}: cross-Hub onChat navigation leak`);
      }
      if (!page.active) {
        assert.equal(page.pickerBusy, false, `seed=${seed}: unmounted page must not be pickerBusy`);
        assert.equal(page.refreshing, false, `seed=${seed}: unmounted page must not be refreshing`);
      }
    }

    // Drain all in-flight operations while still in current mounted/unmounted state.
    let guard = 0;
    while (guard++ < 100 && (pendingPickers.length || pendingUploads.length || pendingStarts.length || pendingSaves.length || pendingRefreshes.length)) {
      harvest();
      if (pendingPickers.length) pendingPickers.shift().deferred.resolve([]);
      if (pendingUploads.length) pendingUploads.shift().deferred.resolve('');
      if (pendingStarts.length) pendingStarts.shift().call.deferred.resolve(undefined);
      if (pendingSaves.length) pendingSaves.shift().deferred.resolve(false);
      if (pendingRefreshes.length) pendingRefreshes.shift().deferred.resolve();
      await flush(4);
      harvest();
    }
    assert.equal(page.pickerBusy, false, `seed=${seed}: pickerBusy must never stay deadlocked after drain`);
    assert.equal(page.refreshing, false, `seed=${seed}: refreshing must never stay deadlocked after drain`);
  }
});
