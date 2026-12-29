import { useEffect, useState, useSyncExternalStore } from 'react';
import { apiError } from '../api/client';

/**
 * A restart this page asked for (or is watching), so the connection guard can
 * say "restarting" instead of "disconnected" while the link is down.
 *
 * - `reboot`: the whole device restarts (saved settings, Backup's reboot).
 * - `agent`: only the Agent restarts; it serves this page, so the link drops too.
 * - `update`: a firmware or business-package update, which restarts the device
 *   or its services on its own schedule.
 * - `reset`: a factory reset, after which the device restarts into setup.
 * - `recovery`: a reboot into USB Loader mode, where the device stays until it is
 *   flashed or booted normally.
 *
 * A page reload clears it. Each kind also expires on its own, so a restart that
 * never comes back falls back to the plain "disconnected" guard.
 */
export type RestartKind = 'reboot' | 'agent' | 'update' | 'reset' | 'recovery';

/** Longer than each flow waits itself (see apply.ts), plus margin. */
const LIMIT_MS: Record<RestartKind, number> = {
  reboot: 4 * 60_000,
  agent: 2 * 60_000,
  update: 15 * 60_000,
  reset: 5 * 60_000,
  recovery: 30 * 60_000,
};

interface Expected {
  kind: RestartKind;
  until: number;
}

let current: Expected | null = null;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((listener) => listener());

export function expectRestart(kind: RestartKind) {
  current = { kind, until: Date.now() + LIMIT_MS[kind] };
  emit();
}

/** Clear the expectation; with a kind, only if that kind is the one expected. */
export function clearExpectedRestart(kind?: RestartKind) {
  if (!current || (kind && current.kind !== kind)) return;
  current = null;
  emit();
}

/**
 * Clear the expectation after its request failed, if the device refused it. A
 * request without a reply may have been accepted: the restart itself can cut
 * the connection first, so the expectation stays until it expires.
 */
export function restartRequestFailed(kind: RestartKind, error: unknown) {
  const { status, reset_pending: pending } = apiError(error);
  if (status && !pending) clearExpectedRestart(kind);
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/** The restart expected right now, or null once none is (or it expired). */
export function useExpectedRestart(): RestartKind | null {
  const expected = useSyncExternalStore(subscribe, () => current);
  const [, expire] = useState(0);
  useEffect(() => {
    if (!expected) return;
    // Re-render when it expires, so the guard falls back to "disconnected".
    const timer = setTimeout(
      () => expire((count) => count + 1),
      Math.max(0, expected.until - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [expected]);
  return expected && expected.until > Date.now() ? expected.kind : null;
}
