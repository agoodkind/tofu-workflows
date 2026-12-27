// Exercise release selection and archive integrity on cache hits and misses.
const assert = require('node:assert/strict');
const { createHash } = require('node:crypto');
const { mkdtempSync, rmSync, writeFileSync } = require('node:fs');
const { tmpdir } = require('node:os');
const { join } = require('node:path');
const test = require('node:test');
const { selectArchive, verifiedArchive } = require('./setup.cjs');

const archive = Buffer.from('release');
const sha256 = createHash('sha256').update(archive).digest('hex');
const url = 'https://example.org/release.tar.gz';

test('select the runner archive and require its release digest', () => {
  const asset = { name: 'tofu-workflows_linux_amd64.tar.gz', browser_download_url: url };
  const release = { tag_name: 'v1', assets: [asset] };
  assert.throws(() => selectArchive(release, 'Linux', 'X64'), /SHA-256/);
  asset.digest = `sha256:${sha256}`;
  assert.deepEqual(selectArchive(release, 'Linux', 'X64'), { url, sha256 });
  assert.throws(() => selectArchive(release, 'macOS', 'ARM64'), /darwin_arm64/);
  assert.throws(() => selectArchive(release, 'Windows', 'X64'), /Unsupported runner/);
});

test('reuse the verified download and reject corrupt archives from either source', async t => {
  const directory = mkdtempSync(join(tmpdir(), 'tofu-workflows-'));
  t.after(() => rmSync(directory, { recursive: true }));
  const path = join(directory, 'archive.tar.gz');
  const miss = { url, sha256, path, cacheHit: false };
  const hit = { ...miss, cacheHit: true };
  const unexpectedDownload = () => assert.fail('Cache hit attempted a download');

  await assert.rejects(verifiedArchive(miss, () => new Response('bad')), /SHA-256/);
  assert.deepEqual(await verifiedArchive(miss, () => new Response(archive)), archive);
  assert.deepEqual(await verifiedArchive(hit, unexpectedDownload), archive);
  writeFileSync(path, 'bad');
  await assert.rejects(verifiedArchive(hit, unexpectedDownload), /SHA-256/);
});
