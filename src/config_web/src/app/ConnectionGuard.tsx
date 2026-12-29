import { useEffect, useRef, useState } from 'react';
import { msg } from '../lib/i18n';
import { Text } from '../components/ui';
import { startConnectionHeartbeat } from './connectionHeartbeat';
import { createPortal } from 'react-dom';
import { postToHost } from '../lib/host';
import { useExpectedRestart, type RestartKind } from '../lib/expectedRestart';
import { useRestartProgressShown } from '../components/overlays';
import type { TextSpec } from '../types';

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

/**
 * What the guard says. A drop the page caused itself (a restart it asked for or
 * an update it is watching) is expected, so it says what is happening and that
 * the page comes back on its own, instead of asking the user to reconnect.
 */
const COPY: Record<RestartKind | 'disconnected', { title: TextSpec; help: TextSpec }> = {
  disconnected: {
    title: msg('connection.disconnected_title', 'Aico Link 已断开连接'),
    help: msg('connection.disconnected_help', '当前页面无法继续操作。请返回并重新连接 Aico Link。'),
  },
  reboot: {
    title: msg('connection.rebooting_title', 'Aico Link 正在重启'),
    help: msg(
      'connection.rebooting_help',
      '重启期间连接会暂时断开，恢复后页面会自动刷新，通常需要 1 分钟左右。',
    ),
  },
  agent: {
    title: msg('connection.agent_restarting_title', 'Agent 正在重启'),
    help: msg('connection.agent_restarting_help', '连接会断开几秒，恢复后页面会自动刷新。'),
  },
  update: {
    title: msg('connection.updating_title', '正在更新，Aico Link 会重启'),
    help: msg(
      'connection.updating_help',
      '更新过程中设备会重启，连接暂时断开是正常的。请保持供电和 USB 连接，恢复后页面会自动刷新，通常需要 1～3 分钟。',
    ),
  },
  reset: {
    title: msg('connection.resetting_title', 'Aico Link 正在恢复出厂设置'),
    help: msg(
      'connection.resetting_help',
      '设备会清除数据并重启，连接会断开。完成后请重新连接并设置。',
    ),
  },
  recovery: {
    title: msg('connection.recovery_title', 'Aico Link 正在进入恢复模式'),
    help: msg(
      'connection.recovery_help',
      '设备会停在 USB 刷机模式（Loader），期间无法访问设置页面。正常启动后，页面会自动刷新。',
    ),
  },
};

export function ConnectionGuard({ reloadPage = reloadDocument }: { reloadPage?: () => void }) {
  const [hostState, setHostState] = useState<HostConnectionState>(initialState);
  const [transportState, setTransportState] = useState<HostConnectionState>('connected');
  const [heartbeatState, setHeartbeatState] = useState<HostConnectionState>('connected');
  const heartbeatDisconnected = useRef(false);
  const guardRef = useRef<HTMLDivElement>(null);
  const expectedRestart = useExpectedRestart();
  const restartProgressShown = useRestartProgressShown();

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

  // A restart's own progress dialog covers the drop; one dialog, not two.
  const shown = disconnected && !restartProgressShown;

  useEffect(() => {
    if (!shown || !guardRef.current) return;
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
  }, [shown]);

  if (!shown) return null;
  const copy = COPY[expectedRestart || 'disconnected'];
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
          <Text value={copy.title} className="connection-guard__title" />
        </span>
        <Text value={copy.help} className="connection-guard__help" />
      </div>
    </div>,
    document.body,
  );
}
