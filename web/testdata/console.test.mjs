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
