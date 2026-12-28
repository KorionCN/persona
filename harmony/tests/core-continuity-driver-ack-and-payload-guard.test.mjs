import test from 'node:test';
import assert from 'node:assert/strict';
import { registerHooks } from 'node:module';

registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier.startsWith('./') && !specifier.endsWith('.ts') && !specifier.endsWith('.mjs') && context.parentURL?.endsWith('.ts')) {
      return { url: new URL(specifier + '.ts', context.parentURL).href, shortCircuit: true };
    }
    return nextResolve(specifier, context);
  }
});

const { CoreContinuityDriver } = await import('../entry/src/main/ets/core/CoreContinuityDriver.ts');

function makeRng(seed) {
  let state = seed >>> 0;
  return () => {
    state = (Math.imul(state, 1664525) + 1013904223) >>> 0;
    return state / 0x100000000;
  };
}

function makeFakeCore() {
  let host;
  let version = 0;
  let queuedPatch = null;
  let lastChat = '';
  const client = {
    open(h) { host = h; },
    dispatch(action) {
      if (action.kind === 'open_chat') {
        lastChat = action.chat;
        return true;
      }
      if (action.kind === 'ack') {
        version++;
        queuedPatch = {
          version,
          ops: queuedPatch?.ops || [],
          covered: version,
          history: 'h1',
          has_more: false,
          loaded_once: true,
          verified: true,
          acked: action.seq
        };
        queueMicrotask(() => {
          try {
            host.changedChat(action.chat, version);
          } catch (_) {
            // Mirror native NAPI callback isolation when host JS throws.
          }
        });
        return true;
      }
      if (action.kind === 'chat') {
        queuedPatch = {
          ops: [{ kind: 'insert', index: 0, json: JSON.stringify({ seq: version + 1, id: `i${version + 1}`, kind: 'text', text: 'ok' }) }]
        };
        return true;
      }
      return true;
    },
    drain(chat) {
      if (chat !== lastChat || !queuedPatch) return null;
      const p = queuedPatch;
      queuedPatch = null;
      return p;
    },
    flush() { return true; },
    close() {}
  };
  return client;
}

function nextTickLabel(label) {
  return new Promise((resolve) => setImmediate(() => resolve(label)));
}

test('CoreContinuityDriver resolves ack waiters even when onStateChanged throws during handleChanged', async () => {
  let calls = 0;
  const driver = new CoreContinuityDriver('chat-1', {
    clientFactory: () => makeFakeCore(),
    callbacks: {
      onStateChanged: () => {
        calls++;
        throw new Error('ui_callback_boom');
      }
    }
  });

  const settled = await Promise.race([
    driver.openChat(null).then(() => 'resolved'),
    nextTickLabel('hung')
  ]);
  assert.equal(settled, 'resolved', 'openChat ack must resolve even if onStateChanged throws');
  assert.equal(calls, 1);

  const latestSettled = await Promise.race([
    driver.latest({ items: [], history: 'h1', fromSeq: 1, toSeq: 1, backlog: true, hasMore: false, moreAfter: false }).then(() => 'resolved'),
    nextTickLabel('hung')
  ]);
  assert.equal(latestSettled, 'resolved', 'latest ack must resolve even if onStateChanged throws');
  driver.close();
});

test('CoreContinuityDriver fallback wirePayload reports malformed or non-object JSON via onRejected instead of throwing', async () => {
  const rejected = [];
  const driver = new CoreContinuityDriver('chat-fallback', {
    clientFactory: null,
    callbacks: {
      onRejected: (reason) => rejected.push(reason)
    }
  });

  for (const badBody of ['{not json', 'null', '[]', '"text"', '42']) {
    await driver.wirePayload('latest', badBody);
  }
  assert.equal(rejected.length, 5);
  assert.equal(driver.rejectionCount, 5);
  driver.close();
});

test('seeded interleaving: random onStateChanged throws and scope resets never deadlock ack waiters across 64 seeds', async () => {
  for (let seed = 1; seed <= 64; seed++) {
    const rng = makeRng(seed);
    const driver = new CoreContinuityDriver(`chat-${seed}`, {
      clientFactory: () => makeFakeCore(),
      callbacks: {
        onStateChanged: () => {
          if (rng() < 0.6) throw new Error(`boom-${seed}`);
        }
      }
    });
    const ops = [driver.openChat(null)];
    if (rng() < 0.5) ops.push(driver.ack());
    if (rng() < 0.3) driver.resetScope();
    const outcome = await Promise.race([
      Promise.all(ops).then(() => 'done'),
      nextTickLabel('hung')
    ]);
    assert.equal(outcome, 'done', `seed=${seed} ack waiters must never deadlock`);
    driver.close();
  }
});
