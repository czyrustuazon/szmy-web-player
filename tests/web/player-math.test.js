import test from 'node:test';
import assert from 'node:assert/strict';
import { levelGain, loopPosition, loopRunTime } from '../../web/js/player.js';

test('loopPosition is linear before the loop end', () => {
  assert.equal(loopPosition(5, 10, 60), 5);
  assert.equal(loopPosition(59.9, 10, 60), 59.9);
});

test('loopPosition wraps back into the loop section', () => {
  assert.equal(loopPosition(60, 10, 60), 10);
  assert.equal(loopPosition(65, 10, 60), 15);
  assert.equal(loopPosition(110, 10, 60), 10);
});

test('loopRunTime counts the first pass to the loop end plus extra passes', () => {
  // intro 10s, loop 10..60 (50s): 2 plays of the loop = 60 + 50 seconds from start
  assert.equal(loopRunTime(0, 10, 60, 2), 110);
  assert.equal(loopRunTime(0, 10, 60, 1), 60);
  // seeking into the loop only shortens the first pass
  assert.equal(loopRunTime(40, 10, 60, 2), 70);
  // a count below 1 is treated as 1
  assert.equal(loopRunTime(0, 10, 60, 0), 60);
});

const db = (g) => Math.round(20 * Math.log10(g) * 10) / 10;

test('levelGain turns loud tracks down to the target', () => {
  assert.equal(db(levelGain({ lufs: -8, peak: 1.2 }, 'standard')), -6);
  assert.equal(db(levelGain({ lufs: -8, peak: 1.2 }, 'quiet')), -10);
  assert.equal(db(levelGain({ lufs: -14, peak: -1 }, 'standard')), 0);
});

test('levelGain raises quiet tracks only as far as their peaks allow', () => {
  assert.equal(db(levelGain({ lufs: -20, peak: -10 }, 'standard')), 6); // room to spare
  assert.equal(db(levelGain({ lufs: -20, peak: -3 }, 'standard')), 2); // stops at -1 dBTP
  assert.equal(db(levelGain({ lufs: -20, peak: 0.5 }, 'standard')), 0); // already peaks high: left alone, not cut
  assert.equal(db(levelGain({ lufs: -40, peak: -30 }, 'standard')), 12); // at most +12 dB
  assert.equal(db(levelGain({ lufs: -30 }, 'standard')), 12); // no peak known
});

test('levelGain never cuts more than 24 dB', () => {
  assert.equal(db(levelGain({ lufs: 20, peak: 3 }, 'standard')), -24);
});

test('levelGain leaves a track unchanged when it cannot or should not act', () => {
  assert.equal(levelGain(null, 'standard'), 1);
  assert.equal(levelGain({ lufs: -8, peak: 0 }, 'off'), 1);
  assert.equal(levelGain({ lufs: -8, peak: 0 }, 'bogus'), 1);
  assert.equal(levelGain({ lufs: -70, peak: -70 }, 'standard'), 1); // silence
  assert.equal(levelGain({ lufs: NaN, peak: 0 }, 'standard'), 1);
});
