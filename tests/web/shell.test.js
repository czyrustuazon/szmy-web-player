import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';

const read = (f) => readFileSync(new URL(`../../web/${f}`, import.meta.url), 'utf8').replaceAll('\r\n', '\n');

// The stylesheet URL carries a hash of its content, so a browser or CDN can
// never pair new HTML with an old cached stylesheet.
test('style.css is linked by its current content hash in index.html and sw.js', () => {
  const want = `/style.css?v=${createHash('sha256').update(read('style.css')).digest('hex').slice(0, 8)}`;
  for (const f of ['index.html', 'sw.js']) {
    const got = read(f).match(/\/style\.css[^"']*/)?.[0];
    assert.equal(got, want, `style.css changed: use ${want} in web/${f}, and bump SHELL in web/sw.js`);
  }
});
