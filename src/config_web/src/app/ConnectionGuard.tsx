import { useEffect, useRef, useState } from 'react';
import { msg } from '../lib/i18n';
import { Text } from '../components/ui';
import { startConnectionHeartbeat } from './connectionHeartbeat';
import { createPortal } from 'react-dom';
import { postToHost } from '../lib/host';

export type HostConnectionState = 'connected' | 'disconnected';

export function heartbeatRecoveryAction(wasDisconnected: boolean, connected: boolean) {
  return {
    disconnected: connected ? false : true,
    reload: connected && wasDisconnected,
  };
}

function initialState(): HostConnectionState {
  return window.__aicoHostConnectionState || 'connected';
}
const reloadDocument = () => window.location.reload();

export function ConnectionGuard({ reloadPage = reloadDocument }: { reloadPage?: () => void }) {
  const [hostState, setHostState] = useState<HostConnectionState>(initialState);
  const [transportState, setTransportState] = useState<HostConnectionState>('connected');
  const [heartbeatState, setHeartbeatState] = useState<HostConnectionState>('connected');
  const heartbeatDisconnected = useRef(false);
  const guardRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const readState = (event: Event) => (event as CustomEvent<HostConnectionState>).detail;
    const onHostConnectionChanged = (event: Event) => {
      const next = readState(event);
      if (next === 'connected' || next === 'disconnected') setHostState(next);
    };
    const onTransportConnectionChanged = (event: Event) => {
      const next = readState(event);
      if (next === 'connected' || next === 'disconnected') setTransportState(next);
    };
    window.addEventListener('aico:host-connection-changed', onHostConnectionChanged);
    window.addEventListener('aico:transport-connection-changed', onTransportConnectionChanged);
    return () => {
      window.removeEventListener('aico:host-connection-changed', onHostConnectionChanged);
      window.removeEventListener('aico:transport-connection-changed', onTransportConnectionChanged);
    };
  }, []);
  useEffect(
    () =>
      startConnectionHeartbeat((connected) => {
        const next = heartbeatRecoveryAction(heartbeatDisconnected.current, connected);
        heartbeatDisconnected.current = next.disconnected;
        if (next.reload) reloadPage();
        else setHeartbeatState(connected ? 'connected' : 'disconnected');
      }),
    [reloadPage],
  );

  const disconnected =
    hostState === 'disconnected' ||
    transportState === 'disconnected' ||
    heartbeatState === 'disconnected';

  useEffect(() => {
    postToHost({ type: 'aico_connection_state', connected: !disconnected });
  }, [disconnected]);

  useEffect(() => {
    if (!disconnected || !guardRef.current) return;
    const guard = guardRef.current;
    const previousFocus =
      document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const background = Array.from(document.body.children).filter(
      (element): element is HTMLElement => element instanceof HTMLElement && element !== guard,
    );
    const previousInert = new Map(background.map((element) => [element, element.inert]));
    background.forEach((element) => {
      element.inert = true;
    });
    guard.focus();
    const keepFocusInGuard = (event: KeyboardEvent) => {
      if (event.key !== 'Tab') return;
      event.preventDefault();
      guard.focus();
    };
    guard.addEventListener('keydown', keepFocusInGuard);
    return () => {
      guard.removeEventListener('keydown', keepFocusInGuard);
      background.forEach((element) => {
        element.inert = previousInert.get(element) || false;
      });
      if (previousFocus?.isConnected) previousFocus.focus();
    };
  }, [disconnected]);

  if (!disconnected) return null;
  return createPortal(
    <div
      ref={guardRef}
      className="connection-guard"
      role="alertdialog"
      aria-modal="true"
      aria-labelledby="connection-guard-title"
      tabIndex={-1}
    >
      <div className="connection-guard__panel">
        <span id="connection-guard-title">
          <Text
            value={msg('connection.disconnected_title', 'Aico Link 已断开连接')}
            className="connection-guard__title"
          />
        </span>
        <Text
          value={msg(
            'connection.disconnected_help',
            '当前页面无法继续操作。请返回并重新连接 Aico Link。',
          )}
          className="connection-guard__help"
        />
      </div>
    </div>,
    document.body,
  );
}
