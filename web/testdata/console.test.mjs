import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';

const page = readFileSync(process.env.CONSOLE_PAGE || new URL('../index.html', import.meta.url), 'utf8');

/* pick returns top level functions and constants of the page by name, with
   globals standing in for the rest of the page. */
function pick(names, globals = {}) {
  const source = names.map((name) => {
    const found = page.match(new RegExp(`^(?:async )?function ${name}\\([\\s\\S]*?^}|^const ${name} = .*;$`, 'm'));
    assert.ok(found, `${name} is not in the page`);
    return found[0];
  }).join('\n');
  return new Function(...Object.keys(globals), `${source}\nreturn { ${names.join(', ')} };`)(...Object.values(globals));
}

const at = (nodeId) => ({ kind: 'node', nsId: 'etri', infraId: 'travel', nodeId });
const step = (playbook) => ({ playbook, status: 'success' });
const up = [step('install-docker.yml'), step('compose-up.yml')];

/* deployment is one of vLLM on node vm1. */
const deployment = (id, status, steps = up, more = {}) => ({
  id, status, request: { type: 'inference', inference: { runtimeId: 'vllm' } },
  nodes: [{ target: at('vm1'), status, steps, serviceUrl: `http://203.0.113.7:8000/${id}` }], ...more
});

const { currentWork } = pick(['targetKey', 'workKeyOf', 'decidesWorkKey', 'currentWork']);

test('the monitor keeps the running deployment behind one that did not touch it', () => {
  const running = deployment('running', 'running');
  for (const [name, later, want] of [
    ['a dry run', deployment('later', 'dry-run', [], { dryRun: true }), 'running'],
    ['a dry run that failed', deployment('later', 'failed', [], { dryRun: true }), 'running'],
    ['a failure before the service started', deployment('later', 'failed', [step('install-docker.yml')]), 'running'],
    ['a record without steps', { ...deployment('later', 'interrupted'), nodes: [{ target: at('vm1'), status: 'interrupted' }] }, 'running'],
    ['one taken down before it started', deployment('later', 'removed', []), 'running'],
    ['a failure of compose-up', deployment('later', 'failed'), 'later'],
    ['a failure of copy-and-run', deployment('later', 'failed', [step('copy-and-run.yml')]), 'later'],
    ['one in progress', deployment('later', 'deploying', []), 'later'],
    ['one waiting', deployment('later', 'pending', []), 'later'],
    ['one taken down', deployment('later', 'removed'), 'later'],
    ['one that could not be taken down', deployment('later', 'remove-failed'), 'later']
  ]) {
    assert.deepEqual(currentWork([later, running]).map((x) => x.d.id), [want], name);
  }
});

test('the monitor lists each node and work key once', () => {
  const app = {
    id: 'app', status: 'partial', request: { type: 'app', app: { name: 'web' } },
    nodes: [
      { target: at('vm1'), status: 'running', steps: [step('copy-and-run.yml')], workKey: 'app-web' },
      { target: at('vm2'), status: 'failed', steps: [] }
    ]
  };
  const rows = currentWork([app, deployment('new', 'running'), deployment('old', 'running')]);
  assert.deepEqual(rows.map((x) => [x.d.id, x.n.target.nodeId, x.wk.key]),
    [['app', 'vm1', 'app-web'], ['new', 'vm1', 'ms-vllm']]);
});

/* refresh runs the automatic refresh of a deployment against answers, one per
   reading, with timers run by hand. It returns what the panel went through. */
async function refresh(answers, readings) {
  const seen = { scrolls: 0, reads: 0, lists: 0, draws: 0, note: '', timer: null };
  const elements = {};
  const $ = (id) => elements[id] ??= {
    style: {}, innerHTML: '', textContent: '', scrollIntoView() { seen.scrolls++; }
  };
  Object.defineProperty($('dp-detail'), 'innerHTML', { set() { seen.draws++; } });
  const answer = (a) => typeof a === 'number' ? { ok: false, status: a, data: null, raw: '' }
    : { ok: true, status: 200, data: a, raw: JSON.stringify(a) };
  const { renderDeploymentDetail } = pick(
    ['DP_BUSY', 'DP_POLL_MS', 'DP_POLL_MAX', 'DP_POLL_NOTE', 'DP_POLL_FAILS', 'renderDeploymentDetail', 'pollDeployment'], {
      $, DP_CURRENT: '', DP_POLL: null, esc: String, wire() {}, whatOf: () => '', depBadge: String, fmtTime: String,
      renderNodeResult: () => '', loadDeployments() { seen.lists++; },
      api: async () => { seen.reads++; return answer(answers[Math.min(seen.reads, answers.length) - 1]); },
      setTimeout: (fn) => { seen.timer = fn; return 1; }, clearTimeout: () => { seen.timer = null; }
    });
  const open = () => { const d = { id: 'd1', status: 'deploying' }; renderDeploymentDetail(d, answer(d)); };
  const run = async (n) => {
    for (let i = 0; i < n && seen.timer; i++) { const fn = seen.timer; seen.timer = null; await fn(); }
    seen.note = $('dp-poll').textContent;
  };
  open();
  await run(readings);
  return { seen, open, run };
}

/* Every reading differs, as the record of a deployment that makes progress. */
const progress = (n) => Array.from({ length: n }, (_, i) => ({ id: 'd1', status: 'deploying', step: i }));

test('the refresh stops after ten minutes and starts again when opened by hand', async () => {
  const { seen, open, run } = await refresh(progress(1000), 500);
  assert.equal(seen.reads, 200);
  assert.match(seen.note, /멈췄습니다/);
  open();
  await run(500);
  assert.equal(seen.reads, 400);
});

test('the refresh scrolls only when the deployment is opened', async () => {
  const { seen } = await refresh(progress(20), 10);
  assert.equal(seen.scrolls, 1);
  assert.equal(seen.draws, 11);
});

test('the refresh leaves an unchanged record on the page alone', async () => {
  const { seen } = await refresh([{ id: 'd1', status: 'deploying' }], 10);
  assert.equal(seen.reads, 10);
  assert.equal(seen.draws, 1);
});

test('the refresh goes on after a passing failure', async () => {
  const [a, b] = progress(2);
  const { seen } = await refresh([a, 502, 0, 429, 503, b, 500, 500, 500, 500, { id: 'd1', status: 'running' }], 50);
  assert.equal(seen.reads, 11);
  assert.equal(seen.lists, 1);
  assert.equal(seen.note, '');
});

test('the refresh gives up after five failures in a row, and at once on one that stays', async () => {
  const down = await refresh([502], 50);
  assert.equal(down.seen.reads, 5);
  assert.match(down.seen.note, /HTTP 502/);
  const gone = await refresh([404], 50);
  assert.equal(gone.seen.reads, 1);
  assert.match(gone.seen.note, /HTTP 404/);
});
