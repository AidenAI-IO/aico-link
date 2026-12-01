import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, expect, it } from 'vitest';
import { ConnectionGuard } from '../app/ConnectionGuard';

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
