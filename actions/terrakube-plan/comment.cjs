// GitHub runners publish plan status before Go setup and after interrupted plans.
const { appendFileSync, readFileSync } = require('node:fs');

const marker = '<!-- terrakube-plan -->';

async function findComment(api, path) {
  for (let page = 1; ; page++) {
    const comments = await api(`${path}?per_page=100&page=${page}`);
    const plan = comments.find(comment => comment.body?.startsWith(marker));
    if (plan || comments.length < 100) return plan;
  }
}

function newerRun(body, run, attempt) {
  const match = body?.split('\n', 2)[1]?.match(/^<!-- terrakube-plan-run:(\d+):(\d+):/);
  if (!match) return false;
  if (match[1] !== run) return BigInt(match[1]) > BigInt(run);
  return Number(match[2]) > Number(attempt);
}

async function updateComment(mode, pull, env, api) {
  const sha = pull.head.sha;
  const run = env.GITHUB_RUN_ID;
  const attempt = env.GITHUB_RUN_ATTEMPT;
  const owner = `<!-- terrakube-plan-run:${run}:${attempt}:${sha} -->`;
  const link = `${env.GITHUB_SERVER_URL}/${env.GITHUB_REPOSITORY}/actions/runs/${run}/attempts/${attempt}`;
  const heading = `### 📋 Terrakube Plan (\`${sha.slice(0, 7)}\`)`;
  const preparing = mode === 'prepare';
  const path = `issues/${pull.number}/comments`;
  const [current, comment] = await Promise.all([
    api(`pulls/${pull.number}`),
    preparing ? findComment(api, path) : api(`issues/comments/${env.TERRAKUBE_PLAN_COMMENT_ID}`),
  ]);

  if (current.head.sha !== sha || newerRun(comment?.body, run, attempt)) {
    console.log('A newer commit or workflow run superseded this plan.');
    return;
  }

  let body;
  if (preparing) {
    body = `${marker}\n${owner}\n${heading}\n\n⏳ Preparing plan`;
  } else {
    if (!comment.body.startsWith(`${marker}\n${owner}\n`)) return;
    const status = env.TERRAKUBE_PLAN_CANCELLED === 'true' ? '🚫 Plan cancelled' : '❌ Plan failed';
    body = `${marker}\n${heading}\n\n${status}`;
  }
  body += `\n\n[View workflow run](${link})\n`;

  const saved = comment
    ? await api(`issues/comments/${comment.id}`, 'PATCH', { body })
    : await api(path, 'POST', { body });
  if (preparing) return { id: saved.id, created: !comment, owner };
}

async function main(mode, env) {
  const { pull_request: pull } = JSON.parse(readFileSync(env.GITHUB_EVENT_PATH, 'utf8'));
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
  if (result) {
    appendFileSync(env.GITHUB_OUTPUT, `id=${result.id}\ncreated=${result.created}\nowner=${result.owner}\n`);
  }
}

if (require.main === module) main(process.argv[2], process.env);
module.exports = { updateComment };
