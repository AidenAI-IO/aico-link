import { useAtomValue } from 'jotai';
import type { PageProps, TailscaleData } from '../types';
import { apiError } from '../api/client';
import { msg } from '../lib/i18n';
import { confirmSheet, toast } from '../components/overlays';
import { Loading } from '../components/Loading';
import { Button, Group, Icon, InlineStatus, Row, Text } from '../components/ui';
import { isInitialLoading } from '../state/resource';

export function TailscalePage({ model, navigate }: PageProps) {
  const resource = model.resources.tailscale;
  const state = useAtomValue(resource.view);
  const { data, busy, stale } = state;
  const labels: Record<string, ReturnType<typeof msg>> = {
    NotInstalled: msg('remote.not_installed', '当前固件未安装 Tailscale'),
    NeedsFirmwareUpdate: msg('remote.update_required', '请更新系统固件以支持远程访问'),
    Stopped: msg('remote.stopped', '未连接'),
    Unavailable: msg('remote.unavailable', '服务暂不可用，请重试'),
    NeedsLogin: msg('remote.needs_login', '等待 Tailscale 登录授权'),
    NeedsMachineAuth: msg('remote.needs_approval', '请在 Tailscale 管理台批准这台设备'),
    Starting: msg('remote.starting', '正在连接…'),
    Running: msg('remote.running', '已连接'),
    NoState: msg('remote.starting', '正在连接…'),
  };
  async function change(action: 'connect' | 'disconnect' | 'logout') {
    if (
      action !== 'connect' &&
      !(await confirmSheet({
        title:
          action === 'logout'
            ? msg('remote.logout', '退出 Tailscale 登录')
            : msg('remote.disconnect', '断开连接'),
        body:
          action === 'logout'
            ? msg(
                'remote.logout_help',
                '设备将退出当前 Tailscale 账号，再次连接需要重新授权。通过远程地址打开的页面会断开。',
              )
            : msg(
                'remote.disconnect_help',
                '停止远程访问并保留设备绑定。通过远程地址打开的页面会断开，USB 和 Wi-Fi 本地访问不受影响。',
              ),
        danger: action === 'logout',
      }))
    )
      return;
    try {
      await resource.mutate(() =>
        model.send<TailscaleData>(
          action === 'logout'
            ? '/api/network/tailscale/session'
            : `/api/network/tailscale/${action}`,
          { method: action === 'logout' ? 'DELETE' : 'POST' },
        ),
      );
    } catch (error) {
      toast(apiError(error).message);
    }
  }
  const connections: Record<string, ReturnType<typeof msg>> = {
    direct: msg('remote.direct', '直连'),
    relay: msg('remote.relay', '中继'),
    'peer-relay': msg('remote.peer_relay', '节点中继'),
    unknown: msg('status.state.unknown', '未知'),
  };
  return (
    <div className="ds-screen">
      <Group
        footnote={msg(
          'remote.help',
          '在远程电脑或手机上安装 Tailscale，并加入同一网络，即可通过组网 IP 访问这台设备。',
        )}
      >
        <div className="ds-product">
          <span className="ds-product__tile" aria-hidden="true">
            <Icon name="grid" size={24} />
          </span>
          <div className="ds-product__body">
            <span className="ds-product__name">Tailscale</span>
            {isInitialLoading(state) ? (
              <Loading />
            ) : (
              <Text
                value={
                  stale
                    ? msg('status.state.unknown', '未知')
                    : labels[data?.state || ''] ||
                      data?.state ||
                      msg('status.state.unknown', '未知')
                }
                className={`ds-product__status ${!stale && data?.state === 'Running' ? 'ds-product__status--success' : ''}`}
              />
            )}
          </div>
        </div>
        {state.error && <InlineStatus error message={state.error} />}
        {data?.dns_name && <Row label={msg('remote.node', '节点名称')} value={data.dns_name} />}
        {data?.ipv4 && <Row label={msg('remote.ip', '组网 IP')} value={data.ipv4} />}
        {[...new Set(data?.health)].slice(0, 3).map((message) => (
          <InlineStatus key={message} message={message} />
        ))}
      </Group>
      {data?.supported && !data.can_connect && (
        <Group
          note={msg(
            'remote.requirements',
            '连接前，请开启局域网访问并设置设备密码。远程访问沿用同一设备密码。',
          )}
        >
          <Row
            label={msg('lan.title', '局域网访问')}
            chevron
            onPress={() => navigate('/advanced/lan')}
          />
          <Row
            label={msg('lan.password', '设备密码')}
            chevron
            onPress={() => navigate('/advanced/password')}
          />
        </Group>
      )}
      {data?.supported && (data.agent_url || data.settings_url) && (
        <Group>
          {data.agent_url && (
            <Row label={msg('remote.open_agent', '打开 Agent')}>
              <a
                className="ds-row__value ds-row__value--link"
                href={data.agent_url}
                target="_blank"
                rel="noopener noreferrer"
              >
                {data.agent_url}
              </a>
            </Row>
          )}
          {data.settings_url && (
            <Row label={msg('remote.open_settings', '远程设置地址')}>
              <a
                className="ds-row__value ds-row__value--link"
                href={data.settings_url}
                target="_blank"
                rel="noopener noreferrer"
              >
                {data.settings_url}
              </a>
            </Row>
          )}
        </Group>
      )}
      {!!data?.peers.length && (
        <Group caption={msg('remote.active_peers', '活动连接')}>
          {data.peers.map((peer) => (
            <Row
              key={peer.id}
              label={peer.name}
              value={connections[peer.connection] || connections.unknown}
            />
          ))}
        </Group>
      )}
      {data?.supported && (
        <div className="page__footer page__footer--bottom page__footer--stack">
          {data.state === 'NeedsLogin' && data.login_url ? (
            <a
              className="ds-btn ds-btn--primary ds-btn--block"
              href={data.login_url}
              target="_blank"
              rel="noopener noreferrer"
              referrerPolicy="no-referrer"
            >
              <Text value={msg('remote.authorize', '打开 Tailscale 登录授权')} />
            </a>
          ) : (
            data.state !== 'Running' && (
              <Button
                block
                disabled={busy || stale || !data.can_connect}
                onClick={() => void change('connect')}
              >
                <Text value={msg('remote.connect', '连接 Tailscale')} />
              </Button>
            )
          )}
          {data.enabled && (
            <Button
              variant="secondary"
              block
              disabled={busy || stale}
              onClick={() => void change('disconnect')}
            >
              <Text value={msg('remote.disconnect', '断开连接')} />
            </Button>
          )}
          <Button
            variant="danger-text"
            block
            disabled={busy || stale}
            onClick={() => void change('logout')}
          >
            <Text value={msg('remote.logout', '退出 Tailscale 登录')} />
          </Button>
        </div>
      )}
    </div>
  );
}
