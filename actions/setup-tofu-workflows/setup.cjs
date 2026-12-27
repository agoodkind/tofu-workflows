// Resolve and verify CLI archives for GitHub Actions runners.
const { execFileSync } = require('node:child_process');
const { createHash } = require('node:crypto');
const { appendFileSync, mkdtempSync, readFileSync, writeFileSync } = require('node:fs');
const { join } = require('node:path');

const latest = 'https://api.github.com/repos/agoodkind/tofu-workflows/releases/latest';

function selectArchive(release, os, arch) {
  const platform = { Linux: 'linux', macOS: 'darwin' }[os];
  const cpu = { X64: 'amd64', ARM64: 'arm64' }[arch];
  if (!platform || !cpu) throw new Error(`Unsupported runner: ${os}/${arch}`);
  const name = `tofu-workflows_${platform}_${cpu}.tar.gz`;
  const asset = release.assets.find(entry => entry.name === name);
  if (!asset?.browser_download_url || !/^sha256:[a-f0-9]{64}$/.test(asset.digest)) {
    throw new Error(`Release ${release.tag_name} requires ${name} with a SHA-256 digest`);
  }
  return { url: asset.browser_download_url, sha256: asset.digest.slice(7) };
}

async function download(url, options) {
  const response = await fetch(url, options);
  if (!response.ok) throw new Error(`Cannot download ${url}: ${response.status} ${response.statusText}`);
  return response;
}

async function verifiedArchive({ url, sha256, cacheHit, path }, get = download) {
  let data;
  if (cacheHit) {
    data = readFileSync(path);
  } else {
    console.log(`Downloading ${url}`);
    const response = await get(url);
    data = Buffer.from(await response.arrayBuffer());
  }
  if (createHash('sha256').update(data).digest('hex') !== sha256) {
    throw new Error(`SHA-256 verification failed for ${url}`);
  }
  if (!cacheHit) writeFileSync(path, data);
  return data;
}

async function main(command) {
  const env = process.env;
  if (command === 'resolve') {
    const response = await download(latest, { headers: { Authorization: `Bearer ${env.GH_TOKEN}` } });
    const release = await response.json();
    const { url, sha256 } = selectArchive(release, env.RUNNER_OS, env.RUNNER_ARCH);
    console.log(`Using tofu-workflows ${release.tag_name}`);
    const path = join(env.RUNNER_TEMP, `tofu-workflows-${sha256}.tar.gz`);
    appendFileSync(env.GITHUB_OUTPUT, `url=${url}\nsha256=${sha256}\npath=${path}\n`);
    return;
  }
  if (command !== 'install') throw new Error('Expected resolve or install');
  const data = await verifiedArchive({
    url: env.ARCHIVE_URL,
    sha256: env.ARCHIVE_SHA256,
    cacheHit: env.CACHE_HIT === 'true',
    path: env.ARCHIVE_PATH,
  });
  const directory = mkdtempSync(join(env.RUNNER_TEMP, 'tofu-workflows-'));
  execFileSync('tar', ['-xzf', '-', '-C', directory, 'tofu-workflows'], { input: data });
  const binary = join(directory, 'tofu-workflows');
  execFileSync(binary, ['--help']);
  appendFileSync(env.GITHUB_OUTPUT, `binary=${binary}\n`);
}

if (require.main === module) {
  main(process.argv[2]).catch(error => {
    console.error(error.message);
    process.exitCode = 1;
  });
}

module.exports = { selectArchive, verifiedArchive };
