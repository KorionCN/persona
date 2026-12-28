import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';

const SOURCE_URL = new URL('../entry/src/main/ets/components/MachineDirectory.ets', import.meta.url);

function loadMachineDirectoryClass() {
  const source = readFileSync(SOURCE_URL, 'utf8');
  const start = source.indexOf('export struct MachineDirectory {');
  assert.notEqual(start, -1, 'MachineDirectory struct must exist');
  const bodyStart = source.indexOf('{', start) + 1;
  const cardsIdx = source.indexOf('private workingAgentOrder?:', bodyStart);
  assert.notEqual(cardsIdx, -1, 'workingAgentOrder marker must exist');

  let body = source.slice(bodyStart, cardsIdx);
  body = body
    .replace(/@Require\s+/g, '')
    .replace(/@Param\s+/g, '')
    .replace(/@Event\s+/g, '')
    .replace(/@Local\s+/g, '')
    .replace(/@Computed\s+/g, '')
    .replace(/@Monitor\([^)]*\)\s*/g, '');

  const tsWrapped = `class MachineDirectory {\n${body}\n}`;
  const jsCode = `${stripTypeScriptTypes(tsWrapped, { mode: 'transform' })}\nreturn MachineDirectory;`;

  let nextTimerId = 1;
  const timers = new Map();
  const fakeSetTimeout = (fn, delay) => {
    const id = nextTimerId++;
    timers.set(id, { fn, delay });
    return id;
  };
  const fakeClearTimeout = (id) => {
    timers.delete(id);
  };

  class MachineReading {
    constructor(raw) {
      this.raw = raw;
      this.latest = raw;
      this.system = raw.system || {};
      this.usage = raw.usage || {};
    }
  }

  class MachineSubscriptionUsage {
    constructor() {
      this.retainCalls = 0;
      this.cancelCalls = 0;
      this.refreshCalls = 0;
    }
    retainOwners() { this.retainCalls++; }
    cancel() { this.cancelCalls++; }
    refresh() { this.refreshCalls++; return Promise.resolve(); }
  }

  const Wire = {
    object(obj, key) {
      const v = obj && typeof obj === 'object' ? obj[key] : undefined;
      return v && typeof v === 'object' && !Array.isArray(v) ? v : {};
    },
    text(obj, key) {
      const v = obj && typeof obj === 'object' ? obj[key] : undefined;
      return typeof v === 'string' ? v : '';
    },
    rows(obj, key) {
      const v = obj && typeof obj === 'object' ? obj[key] : undefined;
      return Array.isArray(v) ? v : [];
    }
  };

  const factory = new Function(
    'MachineReading',
    'MachineSubscriptionUsage',
    'Wire',
    'RANGES',
    'RANGE_SECONDS',
    'machineKey',
    'setTimeout',
    'clearTimeout',
    jsCode
  );

  const MachineDirectory = factory(
    MachineReading,
    MachineSubscriptionUsage,
    Wire,
    ['1h', '6h', '24h'],
    [3600, 21600, 86400],
    (g, m, id) => `${g}:${m}:${id}`,
    fakeSetTimeout,
    fakeClearTimeout
  );

  return { source, MachineDirectory, timers };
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

function makeMachineRow(group, manager, id) {
  return {
    group,
    manager,
    id,
    title: id,
    key: () => `${group}:${manager}:${id}`
  };
}

function createFakeClient(opts = {}) {
  let gen = opts.generation ?? 1;
  let currentScope = opts.scope ?? `${opts.id ?? 'hub-a'}:${opts.manager ?? 'mgr-a'}`;
  const calls = [];
  const refreshCalls = [];
  const profile = { id: opts.id ?? 'hub-a', manager: opts.manager ?? 'mgr-a' };
  const machines = opts.machines ?? [makeMachineRow(profile.id, profile.manager, 'm-1')];
  const client = {
    profile,
    connected: opts.connected ?? true,
    demo: opts.demo ?? false,
    managers: opts.managers ?? [{ id: profile.manager }],
    directoryMachines: machines,
    directorySessions: [],
    calls,
    refreshCalls,
    scope() {
      return currentScope;
    },
    setScope(next) {
      currentScope = next;
    },
    connectionGeneration() {
      return gen;
    },
    bumpGeneration() {
      gen++;
      return gen;
    },
    owns(g, s) {
      return g === gen && s === currentScope;
    },
    directoryOwners() {
      return [client];
    },
    directoryOwnerFor(row) {
      return row && row.group === profile.id && row.manager === profile.manager ? client : undefined;
    },
    refreshDirectory() {
      const d = createDeferred();
      refreshCalls.push(d);
      if (opts.autoResolveRefresh !== false) d.resolve();
      return d.promise;
    },
    repo() {
      return {
        call: (path, method = 'GET', body = {}, op = '', admit) => {
          const d = createDeferred();
          const entry = { path, method, body, op, admit, deferred: d };
          calls.push(entry);
          return d.promise;
        }
      };
    }
  };
  return client;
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

test('silent connectionGeneration drift recovers loading/refreshing without deadlock, restarts polling, and passes admit', async () => {
  const { MachineDirectory, timers } = loadMachineDirectoryClass();
  const hub = createFakeClient();
  const dir = new MachineDirectory();
  dir.model = hub;
  dir.active = true;

  dir.aboutToAppear();
  await flush();
  assert.equal(dir.loading, true);
  assert.equal(hub.calls.length, 1);
  assert.equal(hub.calls[0].path, '/api/v1/metrics');
  assert.equal(typeof hub.calls[0].admit, 'function', '/api/v1/metrics must pass admit predicate');
  assert.equal(hub.calls[0].admit(), true);

  // Simulate user pull-to-refresh + silent connectionGeneration bump without Monitor firing.
  dir.refreshing = true;
  hub.bumpGeneration();
  assert.equal(hub.calls[0].admit(), false, 'admit must turn false after silent generation bump');

  // Stale request completes under old generation.
  hub.calls[0].deferred.resolve({ machines: [{ machine_id: 'm-1', cpu: 99 }] });
  await flush();

  // Recovery must have re-triggered load under live generation (never deadlocked loading=true with dead timer).
  assert.equal(hub.calls.length, 2, 'silent generation drift must schedule a fresh live metrics fetch');
  assert.equal(dir.readings.size, 0, 'stale metrics from old generation must not be committed');

  // Complete fresh live fetch.
  hub.calls[1].deferred.resolve({ machines: [{ machine_id: 'm-1', cpu: 24 }] });
  await flush();

  assert.equal(dir.loading, false, 'loading must clear after live fetch');
  assert.equal(dir.refreshing, false, 'refreshing must clear after live fetch');
  assert.equal(dir.readings.get('hub-a:mgr-a:m-1')?.raw.cpu, 24);
  assert.equal(timers.size, 1, 'polling timer must be rescheduled after recovery');
});

test('stop() clears leaked limitSheet state and mounted guard blocks post-unmount Monitor triggers', async () => {
  const { source, MachineDirectory, timers } = loadMachineDirectoryClass();
  assert.match(source, /@Monitor\([^)]*'model'[^)]*'model\.demo'[^)]*\)/, 'contextChanged must observe model and model.demo');

  const hubA = createFakeClient({ id: 'hub-a', manager: 'mgr-a' });
  const hubB = createFakeClient({ id: 'hub-b', manager: 'mgr-b' });
  const dir = new MachineDirectory();
  dir.model = hubA;
  dir.active = true;
  dir.aboutToAppear();
  await flush();
  hubA.calls[0].deferred.resolve({ machines: [{ machine_id: 'm-1', cpu: 55 }] });
  await flush();
  assert.equal(dir.readings.size, 1);

  // Open MachineLimitSheet on Hub A.
  dir.limitSheetOpen = true;
  dir.limitSheetMachineKey = 'hub-a:mgr-a:m-1';
  dir.limitSheetMachineName = 'Machine A';
  dir.limitSheetFallback = { kind: 'processes', title: 'High procs' };

  // Switch Hub -> limitSheet must be closed and cleared, readings wiped.
  dir.model = hubB;
  dir.contextChanged();
  await flush();

  assert.equal(dir.limitSheetOpen, false, 'Hub switch must close MachineLimitSheet');
  assert.equal(dir.limitSheetMachineKey, '', 'Hub switch must clear limitSheetMachineKey');
  assert.equal(dir.limitSheetFallback, undefined, 'Hub switch must clear limitSheetFallback');
  assert.equal(dir.readings.size, 0, 'Hub switch must clear stale Hub A readings');

  // Unmount: later Monitor notifications must NOT launch loads or timers while unmounted.
  dir.aboutToDisappear();
  assert.equal(timers.size, 0, 'unmount must clear active polling timer');
  const callsAfterUnmount = hubB.calls.length;
  dir.contextChanged();
  dir.selectedChanged();
  await flush();
  assert.equal(hubB.calls.length, callsAfterUnmount, 'unmounted component must ignore Monitor callbacks');
  assert.equal(timers.size, 0, 'unmounted component must not schedule timers');
});

test('detail metrics fetch passes admit and demo toggle clears stale live readings', async () => {
  const { MachineDirectory } = loadMachineDirectoryClass();
  const hub = createFakeClient();
  const m1 = hub.directoryMachines[0];
  const dir = new MachineDirectory();
  dir.model = hub;
  dir.active = true;
  dir.selected = m1;
  dir.aboutToAppear();
  await flush();

  assert.equal(hub.calls.length, 1);
  assert.equal(hub.calls[0].path, '/api/v1/machines/m-1/metrics?range=1h');
  assert.equal(typeof hub.calls[0].admit, 'function', 'detail metrics call must pass admit predicate');
  assert.equal(hub.calls[0].admit(), true);

  hub.calls[0].deferred.resolve({ metrics: { machine_id: 'm-1', cpu: 17 } });
  await flush();
  assert.equal(dir.detailSample?.raw.cpu, 17);

  // Toggle demo mode on the same ClientModel instance: stale live detailSample must clear.
  hub.demo = true;
  dir.contextChanged();
  assert.equal(dir.detailSample, undefined, 'demo toggle must clear stale live detailSample');
});

test('40-seed deterministic interleaving: Hub switches, machine selection, silent generation drift, range switches, and unmount', async () => {
  const { MachineDirectory, timers } = loadMachineDirectoryClass();

  for (let seed = 1; seed <= 40; seed++) {
    const rng = mulberry32(seed);
    const hubs = [
      createFakeClient({
        id: 'hub-1',
        manager: 'mgr-1',
        machines: [makeMachineRow('hub-1', 'mgr-1', 'm-1a'), makeMachineRow('hub-1', 'mgr-1', 'm-1b')]
      }),
      createFakeClient({
        id: 'hub-2',
        manager: 'mgr-2',
        machines: [makeMachineRow('hub-2', 'mgr-2', 'm-2a')]
      })
    ];
    const pending = [];
    for (const h of hubs) {
      h.repo = () => ({
        call: (path, method = 'GET', body = {}, op = '', admit) => {
          const d = createDeferred();
          const entry = { hub: h, path, admit, deferred: d };
          h.calls.push(entry);
          pending.push(entry);
          return d.promise;
        }
      });
    }

    const dir = new MachineDirectory();
    dir.model = hubs[0];
    dir.active = true;
    dir.aboutToAppear();
    await flush(3);

    for (let step = 0; step < 30; step++) {
      const r = rng();
      if (r < 0.14 && !dir.unmounted) {
        const nextHub = hubs[rng() < 0.5 ? 0 : 1];
        dir.model = nextHub;
        nextHub.connected = rng() > 0.15;
        nextHub.demo = rng() < 0.15;
        dir.selected = rng() < 0.4 ? nextHub.directoryMachines[0] : undefined;
        dir.contextChanged();
      } else if (r < 0.26) {
        dir.model.bumpGeneration();
      } else if (r < 0.36 && !dir.unmounted) {
        dir.limitSheetOpen = true;
        dir.limitSheetMachineKey = 'stale:key';
        dir.limitSheetFallback = { kind: 'processes' };
        dir.chooseRange(Math.floor(rng() * 3));
      } else if (r < 0.46 && timers.size > 0) {
        const [tid, entry] = timers.entries().next().value;
        timers.delete(tid);
        entry.fn();
      } else if (r < 0.52 && !dir.unmounted && step > 20) {
        dir.aboutToDisappear();
      } else if (pending.length > 0) {
        const idx = Math.floor(rng() * pending.length);
        const op = pending.splice(idx, 1)[0];
        if (rng() < 0.2) {
          op.deferred.reject(new Error('metrics failed'));
        } else if (op.path === '/api/v1/metrics') {
          op.deferred.resolve({
            machines: op.hub.directoryMachines.map((m) => ({ machine_id: m.id, hub: op.hub.profile.id }))
          });
        } else {
          const m = op.hub.directoryMachines[0];
          op.deferred.resolve({ metrics: { machine_id: m.id, hub: op.hub.profile.id } });
        }
      }
      await flush(4);

      if (dir.unmounted) {
        assert.equal(dir.loading, false, `seed=${seed}: unmounted must not be loading`);
        assert.equal(timers.size, 0, `seed=${seed}: unmounted must have zero timers`);
        assert.equal(dir.limitSheetOpen, false, `seed=${seed}: unmounted must close limitSheet`);
      } else {
        for (const [, reading] of dir.readings.entries()) {
          assert.equal(
            reading.raw.hub,
            dir.model.profile.id,
            `seed=${seed}: cross-Hub reading leak`
          );
        }
        if (dir.detailSample) {
          assert.equal(
            dir.detailSample.raw.hub,
            dir.model.profile.id,
            `seed=${seed}: cross-Hub detailSample leak`
          );
        }
      }
    }

    // Drain while still mounted if mounted: loading/refreshing must never stay deadlocked.
    let guard = 0;
    while (pending.length > 0 && guard++ < 200) {
      const op = pending.shift();
      if (op.path === '/api/v1/metrics') {
        op.deferred.resolve({
          machines: op.hub.directoryMachines.map((m) => ({ machine_id: m.id, hub: op.hub.profile.id }))
        });
      } else {
        const m = op.hub.directoryMachines[0];
        op.deferred.resolve({ metrics: { machine_id: m.id, hub: op.hub.profile.id } });
      }
      await flush(4);
    }
    assert.equal(dir.loading, false, `seed=${seed}: loading must never stay deadlocked after drain`);
    assert.equal(dir.refreshing, false, `seed=${seed}: refreshing must never stay deadlocked after drain`);
    if (!dir.unmounted && dir.active && dir.model.connected) {
      assert.equal(timers.size, 1, `seed=${seed}: active connected directory must keep polling timer alive`);
    }

    dir.aboutToDisappear();
    assert.equal(timers.size, 0, `seed=${seed}: final unmount must leave zero timers`);
  }
});
