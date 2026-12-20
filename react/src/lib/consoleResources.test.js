import test from 'node:test';
import assert from 'node:assert/strict';
import { createConsoleResources, pageResources, refreshCompletedAccountJob, resourcesForMutation } from './consoleResources.js';
import { createAdminSession, clearLegacyCredentials, unlockAdmin } from './adminSession.js';
import { createFieldDraft, configView } from './settingsState.js';
import { navigationItems, pages, sectionFromHash } from './navigation.js';
import { providerAccountRef, providerAccountsSnapshot, supportsAccountAction } from './providerAccounts.js';
import { reconcileAvailableModel } from './playground.js';
import { codeArtsAccountChanges, codeArtsAccountDraft } from './codearts.js';

const deferred = () => { let resolve, reject; const promise = new Promise((yes, no) => { resolve = yes; reject = no; }); return { promise, resolve, reject }; };
const json = (body, status = 200, headers = {}) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json', ...headers } });

test('resource reads deduplicate independently and a failed optional resource preserves its siblings', async () => {
  const pending = deferred(), calls = [];
  const store = createConsoleResources(async path => { calls.push(path); if (path === '/status') return pending.promise; if (path === '/admin/config') throw new Error('offline'); return { data: ['model'] }; });
  const first = store.load('status'), second = store.load('status');
  await Promise.all([store.load('models'), store.load('config')]);
  pending.resolve({ total: 2 }); await Promise.all([first, second]);
  assert.deepEqual(calls.sort(), ['/admin/config', '/admin/models', '/status']);
  assert.equal(store.get('status').data.total, 2);
  assert.deepEqual(store.get('models').data.data, ['model']);
  assert.equal(store.get('config').error.message, 'offline');
});

test('invalidating an in-flight resource cancels it and a late response cannot overwrite readback', async () => {
  const pending = deferred(); let calls = 0, oldSignal;
  const store = createConsoleResources(async (_path, { signal }) => { calls++; if (calls === 1) { oldSignal = signal; return pending.promise; } return { total: 3 }; });
  const old = store.load('status'); await Promise.resolve();
  store.invalidate(['status']); await store.load('status');
  assert.equal(oldSignal.aborted, true);
  pending.resolve({ total: 99 }); await old;
  assert.equal(store.get('status').data.total, 3);
  assert.equal(store.get('status').loading, false);
});

test('label edits invalidate every referencing snapshot without loading history or model catalogs', () => {
  assert.deepEqual(resourcesForMutation('/admin/accounts/workbuddy/u', { body: JSON.stringify({ label: 'new', policy_revision: 'r' }) }), ['accounts', 'status', 'options']);
  const draft = codeArtsAccountDraft({ account_id: 'ca_test', label: 'old', groups: ['ca-users'], manual_models: ['only-model'] });
  const { patch } = codeArtsAccountChanges({ ...draft, label: 'new' });
  assert.deepEqual(patch, { label: 'new' });
  assert.deepEqual(resourcesForMutation('/admin/accounts/codearts/ca_test', { body: JSON.stringify(patch) }), ['accounts', 'status', 'options']);
  assert.deepEqual(codeArtsAccountChanges({ ...draft, manual_models: '' }).patch, { models: [] });
  const affected = resourcesForMutation('/admin/accounts/workbuddy/u', { body: JSON.stringify({ disabled_models: ['unique'] }) });
  for (const resource of ['accounts', 'groups', 'status', 'models', 'options']) assert.ok(affected.includes(resource));
  assert.equal(affected.some(key => key.includes('request')), false);
  assert.deepEqual(resourcesForMutation('/admin/config', { body: JSON.stringify({ billing: {} }) }), ['config']);
  assert.deepEqual(resourcesForMutation('/admin/config', { body: JSON.stringify({ checkin_hours: [9], keepalive_hours: [22], billing: { input_credits_per_1k_tokens: 2 } }) }, { schedule: { checkin_hours: [9], keepalive_hours: [22] } }), ['config']);
  assert.ok(resourcesForMutation('/admin/config', { body: '{}' }).includes('config'));
  assert.ok(!pageResources('pool').includes('config'));
  assert.ok(!pageResources('settings').includes('models'));
});

test('partial mutation outcomes invalidate only resources that could have changed and never replay', async () => {
  let writes = 0, receipt;
  const session = createAdminSession('fixture', { onReceipt: next => { receipt = next; }, fetchRequest: async (_path, options) => {
    if (options.method === 'PATCH') { writes++; return json({ error: 'label_failed', completed_actions: ['disable'], failed_action: 'label', partial: true }, 503, { 'X-WorkBuddy-Management-Commit': 'committed' }); }
    return json({ total: 1 });
  } });
  await session.resources.load('status');
  await assert.rejects(session.api('/admin/accounts/workbuddy/u', { method: 'PATCH', body: '{"disabled":true,"label":"new"}' }));
  assert.equal(writes, 1);
  assert.equal(session.resources.get('status').stale, true);
  assert.deepEqual(receipt.business.completed, ['disable']);
  assert.equal(receipt.business.failedAction, 'label');
  assert.equal(receipt.management.state, 'committed');
  session.dispose();
});

test('not-started management rejection does not invalidate acknowledged snapshots', async () => {
  const session = createAdminSession('', { fetchRequest: async (_path, options) => options.method === 'POST'
    ? json({ error: 'unavailable' }, 503, { 'X-WorkBuddy-Management-Commit': 'not_started' }) : json({ total: 1 }) });
  await session.resources.load('status');
  await assert.rejects(session.api('/admin/checkin', { method: 'POST' }));
  assert.equal(session.resources.get('status').stale, false);
  session.dispose();
});

test('disposing an identity cancels all reads and ignores a late 401 from the old identity', async () => {
  const pending = deferred(); let signal, unauthorized = 0;
  const old = createAdminSession('old-fixture', { onUnauthorized: () => unauthorized++, fetchRequest: async (_path, options) => { signal = options.signal; return pending.promise; } });
  const request = old.api('/admin/models'); old.dispose();
  assert.equal(signal.aborted, true);
  assert.deepEqual(old.headers, {});
  pending.resolve(json({ error: 'expired' }, 401));
  await assert.rejects(request, error => error.name === 'AbortError');
  assert.equal(unauthorized, 0);
  const next = createAdminSession('new-fixture', { fetchRequest: async () => json({ data: ['new'] }) });
  assert.equal(next.resources.get('models').data, null);
  await next.resources.load('models'); assert.deepEqual(next.resources.get('models').data.data, ['new']);
  next.dispose();
});

test('a superseded filter cannot lock an otherwise current identity', async () => {
  const pending = deferred(), controller = new AbortController(); let unauthorized = 0;
  const session = createAdminSession('', { onUnauthorized: () => unauthorized++, fetchRequest: async () => pending.promise });
  const request = session.api('/requests?model=old', { signal: controller.signal });
  controller.abort(); pending.resolve(json({ error: 'expired' }, 401));
  await assert.rejects(request, error => error.name === 'AbortError');
  assert.equal(unauthorized, 0); session.dispose();
});

test('a current 401 is delivered centrally even from pages without their own unauthorized handler', async () => {
  let unauthorized = 0;
  const session = createAdminSession('', { onUnauthorized: () => unauthorized++, fetchRequest: async () => json({ error: 'admin required' }, 401) });
  await assert.rejects(session.api('/admin/groups'), error => error.status === 401);
  assert.equal(unauthorized, 1); session.dispose();
});

test('unlock posts exactly once with the trimmed draft and never puts it in web storage', async () => {
  const calls = [], removed = [];
  clearLegacyCredentials({ localStorage: { removeItem: key => removed.push(key) }, sessionStorage: { removeItem: key => removed.push(key) } });
  assert.equal(removed.length, 2);
  await assert.rejects(unlockAdmin('   ', async () => { throw new Error('must not request'); }), /请输入/);
  const result = await unlockAdmin(' fixture ', async (path, options) => { calls.push([path, options]); return json({ ok: true }); });
  assert.equal(result, 'fixture'); assert.equal(calls.length, 1);
  assert.equal(calls[0][0], '/admin/unlock'); assert.deepEqual(JSON.parse(calls[0][1].body), { key: 'fixture' });
});

test('settings snapshots update pristine fields but never erase dirty or in-flight edits', () => {
  const draft = createFieldDraft(); draft.changed({ mb: 24 });
  assert.deepEqual(draft.sync({ mb: 8, days: 7 }), { days: 7 });
  draft.saved({ mb: 24 }, { mb: 32 }); assert.deepEqual(draft.sync({ mb: 24 }), {});
  draft.saved({ mb: 32 }, { mb: 32 }); assert.deepEqual(draft.sync({ mb: 32 }), { mb: 32 });
  assert.equal(configView({ schedule: { checkin_hours: [10] } }).checkin_hours[0], 10);
  assert.equal(configView({}).features, null);
});

test('unknown providers stay readable and cannot inherit actions, credential fields or write identities', () => {
  const snapshot = providerAccountsSnapshot({ accounts: [
    { provider: 'workbuddy', account_id: 'known', enabled: true },
    { provider: 'future', account_id: 'other', name: 'future account', actions: ['enable'], access_token: 'private' },
    { provider: 'future', account_id: 'other' },
  ], providers: { workbuddy: { available: true } } });
  assert.equal(snapshot.accounts.length, 3);
  assert.equal(new Set(snapshot.accounts.map(account => account.key)).size, 3);
  const unknown = snapshot.accounts[1];
  assert.equal(unknown.readOnly, true); assert.equal(supportsAccountAction(unknown, 'enable'), false);
  assert.equal(unknown.access_token, undefined); assert.throws(() => providerAccountRef(unknown));
  assert.throws(() => providerAccountsSnapshot({ accounts: [{ provider: 'workbuddy', account_id: 'same' }, { provider: 'workbuddy', account_id: 'same' }], providers: {} }));
  assert.throws(() => providerAccountsSnapshot({ accounts: [{ provider: 'workbuddy', account_id: '' }], providers: {} }));
});

test('the page inventory preserves every existing route and drives the entire menu', () => {
  const keys = navigationItems().flatMap(item => item.children || [item]).map(item => item.key);
  assert.deepEqual(keys, pages.map(page => page.key));
  assert.equal(keys.length, 16); assert.equal(new Set(keys).size, 16);
  assert.ok(keys.includes('model-cycles'));
  for (const key of keys) assert.equal(sectionFromHash('#/' + key), key);
  assert.equal(sectionFromHash('#/missing'), 'dashboard');
  assert.equal(sectionFromHash('#/accounts-group'), 'dashboard');
});

test('removing the sole account model clears its selectable value instead of retaining a stale option', () => {
  assert.equal(reconcileAvailableModel([{ id: 'unique' }], 'unique'), 'unique');
  assert.equal(reconcileAvailableModel([{ id: 'other' }], 'unique'), '');
  assert.equal(reconcileAvailableModel([], 'unique'), '');
});

test('job completion supersedes a successful pre-completion cache without reads on ordinary renders', async () => {
  let generation = 'before'; const calls = [];
  const store = createConsoleResources(async path => { calls.push(path); return { generation }; });
  await Promise.all(['accounts', 'groups', 'status', 'models', 'options'].map(key => store.load(key)));
  assert.equal(calls.length, 5);
  generation = 'completed';
  // Ordinary cache use, including a premature POST readback, stays deduplicated.
  await store.load('accounts'); store.get('accounts'); store.get('models');
  assert.equal(store.get('accounts').data.generation, 'before'); assert.equal(calls.length, 5);
  const completion = refreshCompletedAccountJob(store);
  await store.load('accounts'); await completion;
  assert.equal(calls.length, 10);
  for (const key of ['accounts', 'groups', 'status', 'models', 'options']) assert.equal(store.get(key).data.generation, 'completed');
  store.get('accounts'); store.get('status'); assert.equal(calls.length, 10);
});
