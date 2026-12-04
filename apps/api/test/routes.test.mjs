import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { test } from 'node:test';
import { JSLUICE_VERSION } from '@jsminer/adapters';
import { normalize } from '../dist/normalization.js';

const digest = (s) => createHash('sha256').update(s).digest('hex');
const endpoint = (url, method, kind, body_params = [], query_params = []) => ({
  type: 'endpoint',
  url,
  method,
  kind,
  query_params,
  body_params,
});

// What the jsluice worker emits for a bundle that joins service prefixes to a
// constants object: const og="identity/",sg={LOGIN:"api/auth/login",...}.
const output = Buffer.from(
  [
    endpoint('identity/api/auth/login', 'POST', 'fetch', ['email', 'password']),
    endpoint('identity/api/v2/user/videos/EXPR', 'GET', 'fetch'),
    endpoint('/api/orders', 'POST', 'fetch', ['productId', 'quantity']),
    endpoint('/api/orders', '', 'stringLiteral'),
    {
      type: 'done',
      version: JSLUICE_VERSION,
      truncated: false,
      secrets_truncated: false,
      syntax_error: false,
    },
  ]
    .map((r) => JSON.stringify(r))
    .join('\n'),
);

test('Joined routes resolve against the page that runs the script and keep method and body keys', () => {
  const { endpoints } = normalize(output, digest, 'https://app.example.com/dashboard');
  const login = endpoints.find((e) => e.value === 'identity/api/auth/login');
  assert.equal(login.resolved_url, 'https://app.example.com/identity/api/auth/login');
  assert.equal(login.method, 'POST');
  assert.equal(login.kind, 'http_call');
  assert.deepEqual(login.body_params, ['email', 'password']);
  const video = endpoints.find((e) => e.value === 'identity/api/v2/user/videos/EXPR');
  assert.equal(video.dynamic, true);
  assert.equal(video.resolved_url, null);
  // The bare literal is covered by the call that sends it.
  const orders = endpoints.filter((e) => e.value === '/api/orders');
  assert.equal(orders.length, 1);
  assert.deepEqual(orders[0].body_params, ['productId', 'quantity']);
});
