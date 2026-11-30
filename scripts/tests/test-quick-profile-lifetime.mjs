import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { webcrypto } from 'node:crypto';

const profiles = new Map([
  ['quick', { name: 'Quick', temporary: true }],
  ['failed', { name: 'Failed', temporary: true }],
  ['saved', { name: 'Saved' }],
]);
const sessions = new Map([
  ['disconnected', { id: 'disconnected', profileId: 'quick', connected: false }],
  ['retry', { id: 'retry', profileId: 'quick', localOnly: true, pendingConnection: true }],
  ['failed', { id: 'failed', profileId: 'failed', localOnly: true }],
  ['saved', { id: 'saved', profileId: 'saved' }],
  ['closed', { id: 'closed', profileId: 'closed', closed: true }],
]);
const requests = [];
const context = vm.createContext({
  window: { DengPortablePreferences: { ready: true } },
  document: { addEventListener() {} },
  boot: {}, sessions, crypto: webcrypto, TextEncoder,
  profileFor: state => profiles.get(state.profileId),
  native: () => null,
  post: async (path, body) => { requests.push({ path, body }); },
});
vm.runInContext(readFileSync(new URL('../../web/js/window-transfers.js', import.meta.url), 'utf8'), context);
const register = () => context.window.DengWindowTransfers.register();
await register();
assert.deepEqual(Array.from(requests.at(-1).body.quickProfileIds), ['quick', 'failed']);
assert.deepEqual(Array.from(requests.at(-1).body.sessionIds), ['disconnected', 'saved']);
assert.equal(requests.at(-1).path, '/api/windows/views');

context.window.DevShellWindowHidden = true;
await register();
assert.equal(requests.at(-1).body.visible, false);
assert.deepEqual(Array.from(requests.at(-1).body.quickProfileIds), ['quick', 'failed']);

sessions.delete('disconnected');
await register();
assert.deepEqual(Array.from(requests.at(-1).body.quickProfileIds), ['quick', 'failed'], 'pending retry retains the original options');
sessions.delete('retry');
sessions.get('failed').closed = true;
await register();
assert.deepEqual(Array.from(requests.at(-1).body.quickProfileIds), [], 'closed tabs release their references');
console.log('PASS: disconnected, retrying and failed tabs retain temporary profiles, including hidden windows; closed tabs release references.');
