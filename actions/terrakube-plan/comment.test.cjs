// These tests exercise plan comments against an in-memory pull request.
const assert = require('node:assert/strict');
const test = require('node:test');
const { updateComment } = require('./comment.cjs');

const pull = { number: 17, head: { sha: 'abc1234'.padEnd(40, '0') } };
const env = {
  GITHUB_SERVER_URL: 'https://github.com',
  GITHUB_REPOSITORY: 'owner/repo',
  GITHUB_RUN_ID: '42',
  GITHUB_RUN_ATTEMPT: '1',
  TERRAKUBE_PLAN_COMMENT_ID: '101',
};

function github(current = pull) {
  const comments = [];
  async function api(path, method, data) {
    if (path === 'pulls/17') return current;
    if (path === 'issues/17/comments?per_page=100&page=1') return comments;
    if (method === 'POST') {
      assert.equal(path, 'issues/17/comments');
      comments.push({ id: 101, body: data.body });
    } else {
      assert.equal(path, 'issues/comments/101');
      if (method === 'PATCH') comments[0].body = data.body;
    }
    return comments[0];
  }
  return { api, comments };
}

test('preparation creates one comment and reuses it on a rerun', async () => {
  const { api, comments } = github();
  const result = await updateComment('prepare', pull, env, api);
  assert.deepEqual(result, {
    id: 101,
    created: true,
    owner: `<!-- terrakube-plan-run:42:1:${pull.head.sha} -->`,
  });
  assert.ok(comments[0].body.startsWith(`<!-- terrakube-plan -->\n${result.owner}\n`));
  assert.match(comments[0].body, /Preparing plan/);
  assert.match(comments[0].body, /actions\/runs\/42\/attempts\/1/);
  const next = { ...env, GITHUB_RUN_ATTEMPT: '2' };
  const rerun = await updateComment('prepare', pull, next, api);
  assert.equal(rerun.created, false);
  assert.equal(comments.length, 1);
  const body = comments[0].body;
  assert.ok(body.includes(rerun.owner));
  await updateComment('finish', pull, env, api);
  await updateComment('prepare', pull, env, api);
  assert.equal(comments[0].body, body);
});

test('a superseded commit cannot claim a comment', async () => {
  const { api, comments } = github({ head: { sha: 'b'.repeat(40) } });
  assert.equal(await updateComment('prepare', pull, env, api), undefined);
  assert.equal(comments.length, 0);
});

test('failure and cancellation only replace an active status', async () => {
  for (const [cancelled, label] of [['false', 'Plan failed'], ['true', 'Plan cancelled']]) {
    const { api, comments } = github();
    const { owner } = await updateComment('prepare', pull, env, api);
    await updateComment('finish', pull, { ...env, TERRAKUBE_PLAN_CANCELLED: cancelled }, api);
    assert.ok(comments[0].body.includes(label));
    assert.ok(!comments[0].body.includes(owner));
    const result = '<!-- terrakube-plan -->\nFailed workspace details';
    comments[0].body = result;
    await updateComment('finish', pull, env, api);
    assert.equal(comments[0].body, result);
  }
});
