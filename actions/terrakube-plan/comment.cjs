// GitHub Actions updates one status comment for the current pull request commit.
const { appendFileSync, readFileSync } = require('node:fs');
const { join } = require('node:path');

const template = readFileSync(join(__dirname, 'comment.md.tmpl'), 'utf8');
const markerTemplate = readFileSync(join(__dirname, '../../internal/terrakubequeue/marker.tmpl'), 'utf8').trimEnd();
const status = {
  prepare: '⏳ GitHub Actions is preparing the plan.',
  failed: '❌ The plan workflow failed.',
  cancelled: '🚫 GitHub Actions canceled this run.',
};
const marker = markerTemplate.replace('{{key}}', 'terrakube-plan');

async function findComment(api, path) {
  for (let page = 1; ; page++) {
    const comments = await api(`${path}?per_page=100&page=${page}`);
    const plan = comments.find(comment => comment.body?.startsWith(marker));
    if (plan || comments.length < 100) return plan;
  }
}

function renderComment(mode, sha, metadata, run) {
  return template
    .replace('{{metadata}}', metadata)
    .replace('{{commit}}', sha.slice(0, 7))
    .replace('{{status}}', status[mode])
    .replace('{{run}}', run);
}

async function updateComment(mode, pull, env, api) {
  if (!Object.hasOwn(status, mode)) throw new Error('Expected prepare, failed, or cancelled');
  const sha = pull.head.sha;
  const runID = env.GITHUB_RUN_ID;
  const attempt = env.GITHUB_RUN_ATTEMPT;
  const run = `${env.GITHUB_SERVER_URL}/${env.GITHUB_REPOSITORY}/actions/runs/${runID}/attempts/${attempt}`;
  const owner = markerTemplate.replace('{{key}}', `terrakube-plan-run:${runID}:${attempt}:${sha}`);
  const active = `${marker}\n${owner}`;
  const path = `issues/${pull.number}/comments`;
  const comment = await findComment(api, path);

  if (mode !== 'prepare') {
    // A plan result or a newer run already replaced the status that this run posted.
    if (!comment?.body.startsWith(`${active}\n`)) return;
    const body = renderComment(mode, sha, marker, run);
    await api(`issues/comments/${comment.id}`, 'PATCH', { body });
    return;
  }

  const body = renderComment(mode, sha, active, run);
  const saved = comment
    ? await api(`issues/comments/${comment.id}`, 'PATCH', { body })
    : await api(path, 'POST', { body });
  return { id: saved.id, created: !comment, owner, run };
}

async function main(mode, env) {
  const { pull_request: pull } = JSON.parse(readFileSync(env.GITHUB_EVENT_PATH, 'utf8'));
  if (pull.head?.repo?.full_name && pull.head.repo.full_name !== env.GITHUB_REPOSITORY) return;
  const result = await updateComment(mode, pull, env, async (path, method = 'GET', payload) => {
    const response = await fetch(`${env.GITHUB_API_URL}/repos/${env.GITHUB_REPOSITORY}/${path}`, {
      method,
      headers: {
        Authorization: `Bearer ${env.GITHUB_TOKEN}`,
        'Content-Type': 'application/json',
      },
      body: JSON.stringify(payload),
      signal: AbortSignal.timeout(30000),
    });
    if (!response.ok) throw new Error(`GitHub ${method} ${path} failed: ${response.status} ${response.statusText}`);
    return response.json();
  });
  for (const [name, value] of Object.entries(result ?? {})) {
    appendFileSync(env.GITHUB_OUTPUT, `${name}=${value}\n`);
  }
}

main(process.argv[2], process.env);
