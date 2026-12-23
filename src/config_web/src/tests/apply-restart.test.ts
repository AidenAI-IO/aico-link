import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { performRestart } from '../lib/apply';
import { showProgress } from '../components/overlays';

vi.mock('../lib/host', () => ({ postToHost: vi.fn() }));
vi.mock('../components/overlays', () => ({ confirmSheet: vi.fn(), showProgress: vi.fn() }));

const progress = { remove: vi.fn(), fail: vi.fn() };

beforeEach(() => {
  vi.useFakeTimers();
  vi.mocked(showProgress).mockReturnValue(progress);
  // The probe answers; the restart request itself never does.
  vi.stubGlobal(
    'fetch',
    vi.fn((url: string, options?: RequestInit) => {
      if (url === '/api/config/application')
        return Promise.resolve(new Response(JSON.stringify({ boot_id: 'a', runtime_id: 'r' })));
      return new Promise((_, reject) =>
        options?.signal?.addEventListener('abort', () => reject(new Error('aborted'))),
      );
    }),
  );
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  progress.remove.mockClear();
  progress.fail.mockClear();
});

it.each(['reboot', 'agent_restart'])(
  'fails a %s whose request hangs instead of waiting forever',
  async (level) => {
    const done = performRestart(level);
    await vi.advanceTimersByTimeAsync(15_000);
    await expect(done).resolves.toBe(false);
    expect(progress.fail).toHaveBeenCalledTimes(1);
  },
);
