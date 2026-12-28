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

const { QuotaTileExpiry } = await import('../entry/src/main/ets/core/ResourcesCore.ts');

function makeRng(seed) {
  let state = seed >>> 0;
  return () => {
    state = (Math.imul(state, 1664525) + 1013904223) >>> 0;
    return state / 0x100000000;
  };
}

test('QuotaTileExpiry re-arms across 32-bit setTimeout clamp and only invokes changed() once the deadline actually elapses', (t) => {
  const START = 1_765_000_000_000;
  t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: START });

  // 30-day deadline exceeds 2147483647 ms (~24.85 days) max setTimeout delay
  const THIRTY_DAYS_MS = 30 * 24 * 60 * 60 * 1000;
  const deadline = START + THIRTY_DAYS_MS;
  const fired = [];
  const expiry = new QuotaTileExpiry();
  expiry.setActive(true);
  expiry.watchDeadlines([deadline], START, (at) => fired.push(at));

  // First clamped timer chunk fires at 2147483647 ms: deadline has NOT arrived yet!
  t.mock.timers.tick(2147483647);
  assert.deepEqual(fired, [], 'clamped intermediate wakeup must not fire changed() before deadline');

  // Remaining time until 30 days elapses
  const remaining = THIRTY_DAYS_MS - 2147483647;
  t.mock.timers.tick(remaining - 1);
  assert.deepEqual(fired, [], 'must not fire 1 ms before deadline');

  t.mock.timers.tick(1);
  assert.deepEqual(fired, [deadline], 'must fire exactly once at the true 30-day deadline');
});

test('QuotaTileExpiry ignores NaN/Infinity deadlines and handles active/clear interleavings across 64 seeds', (t) => {
  const BASE = 1_765_000_000_000;
  t.mock.timers.enable({ apis: ['Date', 'setTimeout'], now: BASE });

  for (let seed = 1; seed <= 64; seed++) {
    const rng = makeRng(seed);
    const now0 = Date.now();
    const d1 = now0 + 1000 + Math.floor(rng() * 5000);
    const longSpan = rng() < 0.5 ? 2147483647 + 5000 + Math.floor(rng() * 10_000) : 10_000;
    const d2 = d1 + longSpan;
    const fired = [];
    const expiry = new QuotaTileExpiry();
    expiry.watchDeadlines([Number.NaN, Number.POSITIVE_INFINITY, d2, d1], now0, (at) => fired.push(at));

    // Toggle active off/on before d1
    const pauseBeforeD1 = rng() < 0.5;
    expiry.setActive(!pauseBeforeD1);
    t.mock.timers.tick(d1 - now0 + 500);
    if (pauseBeforeD1) {
      assert.deepEqual(fired, [], `seed=${seed} inactive expiry must not fire`);
      expiry.setActive(true);
    }
    assert.equal(fired.length, 1, `seed=${seed} d1 must fire once`);
    assert.ok(fired[0] >= d1, `seed=${seed} fired[0] must be >= d1`);

    // Advance partway across d2 (including across 2147483647 clamp if longSpan > 2^31-1)
    if (longSpan > 2147483647) {
      t.mock.timers.tick(2147483647);
      assert.equal(fired.length, 1, `seed=${seed} must not fire prematurely at 32-bit clamp`);
      t.mock.timers.tick(d2 - Date.now());
    } else {
      t.mock.timers.tick(d2 - Date.now());
    }
    assert.equal(fired.length, 2, `seed=${seed} d2 must fire once at true deadline`);
    assert.ok(fired[1] >= d2, `seed=${seed} fired[1] must be >= d2`);
    expiry.clear();
  }
});
