import { afterEach, expect, it } from 'vitest';
import { applyLocale } from '../lib/i18n';
import { requestErrorText } from '../lib/requestErrors';

afterEach(() => applyLocale('zh-CN'));

it.each([
  'agent speaker request failed: Get "http://127.0.0.1:8080/api/speaker/status": dial tcp 127.0.0.1:8080: connect: connection refused',
  'agent memory reset request failed: Post "http://127.0.0.1:8080/api/memory/reset": EOF',
  'agent config reload request failed: Post "http://unix/reload": dial unix /run/aico/agent.sock: connect: no such file or directory',
])('explains an Agent that is not listening instead of showing the socket error: %s', (raw) => {
  applyLocale('en-US');
  expect(requestErrorText(raw)).toBe(
    'The Agent is not running or is restarting, so this cannot be loaded right now. Try again in a moment.',
  );
});

it('keeps other Agent diagnostics as the server wrote them', () => {
  const rejected = 'agent speaker request failed: speaker gate is disabled';
  expect(requestErrorText(rejected)).toBe(rejected);
  expect(requestErrorText('unified User Agent requires realtime text/context support')).toBe(
    'unified User Agent requires realtime text/context support',
  );
});
