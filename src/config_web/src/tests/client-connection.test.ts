import { afterEach, expect, it, vi } from 'vitest';
import { performRequest } from '../api/client';

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it('publishes transport disconnect and recovery around network failures', async () => {
  const states: string[] = [];
  window.addEventListener('aico:transport-connection-changed', (event) =>
    states.push((event as CustomEvent<string>).detail),
  );
  vi.stubGlobal('fetch', vi.fn().mockRejectedValueOnce(new TypeError('Failed to fetch')));

  await expect(performRequest('/api/device/status')).rejects.toThrow('Failed to fetch');
  expect(states).toEqual(['disconnected']);

  vi.mocked(fetch).mockResolvedValueOnce(new Response('{}', { status: 200 }));
  await performRequest('/api/device/status');
  expect(states).toEqual(['disconnected', 'connected']);
});

it('treats an HTTP response as a reachable transport', async () => {
  const states: string[] = [];
  window.addEventListener('aico:transport-connection-changed', (event) =>
    states.push((event as CustomEvent<string>).detail),
  );
  vi.stubGlobal(
    'fetch',
    vi.fn().mockResolvedValue(new Response('{"error":"busy"}', { status: 503 })),
  );

  await expect(performRequest('/api/device/status')).rejects.toThrow('busy');
  expect(states).toEqual(['connected']);
});

it('publishes resource timeouts but ignores intentional request cancellation', async () => {
  const states: string[] = [];
  window.addEventListener('aico:transport-connection-changed', (event) =>
    states.push((event as CustomEvent<string>).detail),
  );
  vi.stubGlobal(
    'fetch',
    vi.fn((_path, options?: RequestInit) => {
      const signal = options?.signal;
      return new Promise((_resolve, reject) =>
        signal?.addEventListener('abort', () => reject(signal.reason), { once: true }),
      );
    }),
  );

  const timeout = new AbortController();
  const timedOut = performRequest('/api/device/status', { signal: timeout.signal });
  timeout.abort(new Error('Status request timed out'));
  await expect(timedOut).rejects.toThrow('Status request timed out');
  expect(states).toEqual(['disconnected']);

  const cancel = new AbortController();
  const cancelled = performRequest('/api/device/status', { signal: cancel.signal });
  cancel.abort(new Error('Status request cancelled'));
  await expect(cancelled).rejects.toThrow('Status request cancelled');
  expect(states).toEqual(['disconnected']);
});
