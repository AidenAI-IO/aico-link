import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { KeepAlive } from '../app/KeepAlive';
import { ConnectionGuard } from '../app/ConnectionGuard';
import { startConnectionHeartbeat } from '../app/connectionHeartbeat';
import { postToHost } from '../lib/host';
import { clearExpectedRestart, expectRestart } from '../lib/expectedRestart';
import { showProgress } from '../components/overlays';
import { msg } from '../lib/i18n';

vi.mock('../app/connectionHeartbeat', () => ({ startConnectionHeartbeat: vi.fn() }));
vi.mock('../lib/host', () => ({ postToHost: vi.fn() }));

let publishHeartbeat: (connected: boolean) => void;

beforeEach(() => {
  vi.mocked(postToHost).mockClear();
  vi.mocked(startConnectionHeartbeat).mockImplementation((publish) => {
    publishHeartbeat = publish;
    return vi.fn();
  });
});

it('reports aggregate connection state to the native host', () => {
  render(<ConnectionGuard />);
  expect(postToHost).toHaveBeenLastCalledWith({ type: 'aico_connection_state', connected: true });

  act(() =>
    window.dispatchEvent(
      new CustomEvent('aico:transport-connection-changed', { detail: 'disconnected' }),
    ),
  );
  expect(postToHost).toHaveBeenLastCalledWith({
    type: 'aico_connection_state',
    connected: false,
  });

  act(() => publishHeartbeat(false));
  act(() =>
    window.dispatchEvent(
      new CustomEvent('aico:transport-connection-changed', { detail: 'connected' }),
    ),
  );
  expect(postToHost).toHaveBeenLastCalledWith({
    type: 'aico_connection_state',
    connected: false,
  });
});

afterEach(() => {
  cleanup();
  clearExpectedRestart();
  vi.useRealTimers();
  delete window.__aicoHostConnectionState;
});

it('blocks interaction when the native host reports a disconnect and clears after reconnect', () => {
  render(<ConnectionGuard />);
  expect(screen.queryByRole('alertdialog')).toBe(null);

  act(() =>
    window.dispatchEvent(
      new CustomEvent('aico:host-connection-changed', { detail: 'disconnected' }),
    ),
  );
  expect(screen.getByRole('alertdialog')).toBeTruthy();
  expect(screen.getByText('Aico Link disconnected')).toBeTruthy();

  act(() =>
    window.dispatchEvent(new CustomEvent('aico:host-connection-changed', { detail: 'connected' })),
  );
  expect(screen.queryByRole('alertdialog')).toBe(null);
});

it('names the alert, isolates background focus, and restores focus after reconnect', () => {
  render(
    <div>
      <button>Background action</button>
      <ConnectionGuard />
    </div>,
  );
  const button = screen.getByRole('button', { name: 'Background action' });
  button.focus();

  act(() =>
    window.dispatchEvent(
      new CustomEvent('aico:host-connection-changed', { detail: 'disconnected' }),
    ),
  );
  const alert = screen.getByRole('alertdialog', { name: 'Aico Link disconnected' });
  expect(document.activeElement).toBe(alert);
  expect(button.parentElement?.parentElement?.inert).toBe(true);

  act(() => alert.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', bubbles: true })));
  expect(document.activeElement).toBe(alert);

  act(() =>
    window.dispatchEvent(new CustomEvent('aico:host-connection-changed', { detail: 'connected' })),
  );
  expect(button.parentElement?.parentElement?.inert).toBe(false);
  expect(document.activeElement).toBe(button);
});

it('preserves existing modal inertness when the guard clears', () => {
  const app = document.createElement('div');
  app.id = 'modal-app';
  app.inert = true;
  document.body.append(app);
  render(<ConnectionGuard />);

  act(() =>
    window.dispatchEvent(
      new CustomEvent('aico:host-connection-changed', { detail: 'disconnected' }),
    ),
  );
  expect(app.inert).toBe(true);

  act(() =>
    window.dispatchEvent(new CustomEvent('aico:host-connection-changed', { detail: 'connected' })),
  );
  expect(app.inert).toBe(true);
  app.remove();
});

it('renders the guard from connection state injected before React starts', () => {
  window.__aicoHostConnectionState = 'disconnected';
  render(<ConnectionGuard />);
  expect(screen.getByRole('alertdialog')).toBeTruthy();
});

it('blocks on API transport failure and recovers after the transport reconnects', () => {
  render(<ConnectionGuard />);

  act(() =>
    window.dispatchEvent(
      new CustomEvent('aico:transport-connection-changed', { detail: 'disconnected' }),
    ),
  );
  expect(screen.getByRole('alertdialog')).toBeTruthy();

  act(() =>
    window.dispatchEvent(
      new CustomEvent('aico:transport-connection-changed', { detail: 'connected' }),
    ),
  );
  expect(screen.queryByRole('alertdialog')).toBe(null);
});

it('reloads only when a heartbeat recovers after reporting a disconnect', () => {
  const reloadPage = vi.fn();
  render(<ConnectionGuard reloadPage={reloadPage} />);

  act(() => publishHeartbeat(true));
  expect(reloadPage).not.toHaveBeenCalled();

  act(() => publishHeartbeat(false));
  expect(screen.getByRole('alertdialog')).toBeTruthy();

  act(() => publishHeartbeat(true));
  expect(reloadPage).toHaveBeenCalledTimes(1);
});

const disconnect = () =>
  act(() =>
    window.dispatchEvent(
      new CustomEvent('aico:host-connection-changed', { detail: 'disconnected' }),
    ),
  );

it.each([
  ['reboot', 'Aico Link is restarting'],
  ['agent', 'Agent is restarting'],
  ['update', 'Updating. Aico Link will restart'],
  ['reset', 'Aico Link is resetting'],
  ['recovery', 'Aico Link is entering recovery mode'],
] as const)('says a %s the page asked for is a restart, not a disconnect', (kind, title) => {
  render(<ConnectionGuard />);
  act(() => expectRestart(kind));
  disconnect();
  expect(screen.getByRole('alertdialog', { name: title })).toBeTruthy();
  expect(screen.queryByText('Aico Link disconnected')).toBe(null);
  expect(screen.queryByText(/Go back and reconnect/)).toBe(null);
});

it('falls back to the disconnected copy once the restart is cleared', () => {
  render(<ConnectionGuard />);
  act(() => expectRestart('reboot'));
  disconnect();
  act(() => clearExpectedRestart('agent'));
  expect(screen.getByRole('alertdialog', { name: 'Aico Link is restarting' })).toBeTruthy();
  act(() => clearExpectedRestart());
  expect(screen.getByRole('alertdialog', { name: 'Aico Link disconnected' })).toBeTruthy();
});

it('falls back to the disconnected copy when a restart never comes back', () => {
  vi.useFakeTimers();
  render(<ConnectionGuard />);
  act(() => expectRestart('agent'));
  disconnect();
  expect(screen.getByRole('alertdialog', { name: 'Agent is restarting' })).toBeTruthy();
  act(() => vi.advanceTimersByTime(2 * 60_000 + 1));
  expect(screen.getByRole('alertdialog', { name: 'Aico Link disconnected' })).toBeTruthy();
});

it('does not stack over the restart progress dialog, and returns if the restart fails', () => {
  render(<ConnectionGuard />);
  act(() => expectRestart('reboot'));
  let progress!: ReturnType<typeof showProgress>;
  act(() => {
    progress = showProgress(
      msg('apply.rebooting', '设备正在重启…'),
      msg('apply.rebooting_body', ''),
    );
  });
  disconnect();
  expect(screen.queryByRole('alertdialog')).toBe(null);
  // The page still tells the host the link is down.
  expect(postToHost).toHaveBeenLastCalledWith({ type: 'aico_connection_state', connected: false });

  act(() => {
    clearExpectedRestart();
    progress.fail('Timed out');
  });
  expect(screen.getByRole('alertdialog', { name: 'Aico Link disconnected' })).toBeTruthy();
  act(() => progress.remove());
});

it('retries foreground keepalives without blocking settings and pauses when hidden', async () => {
  vi.useFakeTimers();
  const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  const send = vi.fn().mockRejectedValueOnce(new Error('offline')).mockResolvedValue({ ok: true });
  vi.stubGlobal('fetch', send);
  try {
    render(
      <>
        <KeepAlive />
        <ConnectionGuard />
      </>,
    );
    expect(send).toHaveBeenCalledWith(
      '/api/keepalive',
      expect.objectContaining({ method: 'POST' }),
    );
    await act(() => vi.advanceTimersByTimeAsync(15000));
    expect(send).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole('alertdialog')).toBeNull();
    hidden.mockReturnValue(true);
    document.dispatchEvent(new Event('visibilitychange'));
    await act(() => vi.advanceTimersByTimeAsync(60000));
    expect(send).toHaveBeenCalledTimes(2);
    hidden.mockReturnValue(false);
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'));
    });
    expect(send).toHaveBeenCalledTimes(3);
  } finally {
    cleanup();
    hidden.mockRestore();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  }
});
