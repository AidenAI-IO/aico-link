import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { KeepAlive } from '../app/KeepAlive';
import { ConnectionGuard } from '../app/ConnectionGuard';
import { startConnectionHeartbeat } from '../app/connectionHeartbeat';
import { postToHost } from '../lib/host';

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
