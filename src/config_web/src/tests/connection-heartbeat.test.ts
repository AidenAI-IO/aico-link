import { afterEach, expect, it, vi } from 'vitest';
import {
  CONNECTION_HEARTBEAT_INTERVAL_MS,
  startConnectionHeartbeat,
} from '../app/connectionHeartbeat';
import { heartbeatRecoveryAction } from '../app/ConnectionGuard';

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

it('reports a disconnect after two failed heartbeats and recovers on the next response', async () => {
  vi.useFakeTimers();
  const states: boolean[] = [];
  const probe = vi
    .fn<(signal: AbortSignal) => Promise<unknown>>()
    .mockRejectedValueOnce(new Error('offline'))
    .mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValue(new Response(null, { status: 405 }));
  const stop = startConnectionHeartbeat((connected) => states.push(connected), probe);

  await vi.advanceTimersByTimeAsync(CONNECTION_HEARTBEAT_INTERVAL_MS);
  expect(states).toEqual([false]);
  await vi.advanceTimersByTimeAsync(CONNECTION_HEARTBEAT_INTERVAL_MS);
  expect(states).toEqual([false, true]);
  expect(probe).toHaveBeenCalledTimes(3);
  stop();
});

it('never overlaps heartbeat requests', async () => {
  vi.useFakeTimers();
  let resolve!: () => void;
  const probe = vi.fn(
    () =>
      new Promise<void>((done) => {
        resolve = done;
      }),
  );
  const stop = startConnectionHeartbeat(() => {}, probe);

  await vi.advanceTimersByTimeAsync(CONNECTION_HEARTBEAT_INTERVAL_MS * 4);
  expect(probe).toHaveBeenCalledTimes(1);
  resolve();
  await Promise.resolve();
  await vi.advanceTimersByTimeAsync(CONNECTION_HEARTBEAT_INTERVAL_MS);
  expect(probe).toHaveBeenCalledTimes(2);
  stop();
});

it('does not count visibility or teardown cancellation as a failure', async () => {
  vi.useFakeTimers();
  const states: boolean[] = [];
  const probe = vi.fn(
    (signal: AbortSignal) =>
      new Promise<void>((_resolve, reject) =>
        signal.addEventListener('abort', () => reject(signal.reason), { once: true }),
      ),
  );
  const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  const stop = startConnectionHeartbeat((connected) => states.push(connected), probe);

  hidden.mockReturnValue(true);
  document.dispatchEvent(new Event('visibilitychange'));
  await Promise.resolve();
  expect(states).toEqual([]);

  hidden.mockReturnValue(false);
  document.dispatchEvent(new Event('visibilitychange'));
  stop();
  await Promise.resolve();
  expect(states).toEqual([]);
});

it('reloads only on the first successful heartbeat after a disconnect', () => {
  expect(heartbeatRecoveryAction(false, true)).toEqual({ disconnected: false, reload: false });
  expect(heartbeatRecoveryAction(false, false)).toEqual({ disconnected: true, reload: false });
  expect(heartbeatRecoveryAction(true, false)).toEqual({ disconnected: true, reload: false });
  expect(heartbeatRecoveryAction(true, true)).toEqual({ disconnected: false, reload: true });
});
