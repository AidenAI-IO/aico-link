import { useEffect, useRef, useState } from 'react';
import { msg } from '../lib/i18n';
import { Text } from '../components/ui';
import { startConnectionHeartbeat } from './connectionHeartbeat';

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

  if (
    hostState !== 'disconnected' &&
    transportState !== 'disconnected' &&
    heartbeatState !== 'disconnected'
  )
    return null;
  return (
    <div className="connection-guard" role="alertdialog" aria-modal="true">
      <div className="connection-guard__panel">
        <Text
          value={msg('connection.disconnected_title', 'Aico Link 已断开连接')}
          className="connection-guard__title"
        />
        <Text
          value={msg(
            'connection.disconnected_help',
            '当前页面无法继续操作。请返回并重新连接 Aico Link。',
          )}
          className="connection-guard__help"
        />
      </div>
    </div>
  );
}
