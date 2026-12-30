import type { FormEvent } from 'react';
import type { DeviceState } from '../state/device';
import type { PageProps, MirroringData, OperationResult } from '../types';
import { useEffect, useRef, useState } from 'react';
import { useAtomValue } from 'jotai';
import { useSettings } from '../hooks/settings';
import { Modal, confirmSheet } from '../components/overlays';
import { msg, resolve, t } from '../lib/i18n';
import { toast } from '../components/overlays';
import { APPLY_REBOOT, performRestart } from '../lib/apply';
import { isEmbedded } from '../lib/environment';
import { postToHost } from '../lib/host';
import { expectRestart, restartRequestFailed } from '../lib/expectedRestart';
import { LOCAL_ITEMS } from '../app/navItems';
import { terminalUrl } from './Advanced';
import { ChoiceRow } from '../components/choices';
import { FILESYSTEMS, BackupPanel } from './Backup';
import { MCPTokensPanel } from './MCP';
import { Button, Group, Icon, IconTile, InlineStatus, Row, Switch, Text } from '../components/ui';
import { ConfigField, QueryError, ValueField } from '../components/fields';
import { Loading } from '../components/Loading';
import { isInitialLoading } from '../state/resource';
import { apiError } from '../api/client';

const report = (error: unknown) => toast(error instanceof Error ? error.message : String(error));
const json = (body: unknown) => ({
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(body),
});

export function USBInternet({ model }: { model: DeviceState }) {
  const resource = useAtomValue(model.resources.usb.view);
  const { data, stale, busy } = resource;
  const loading = isInitialLoading(resource);
  const label = msg('usb_internet.title', 'USB 联网');
  const status = stale
    ? msg('usb_internet.unavailable', '无法读取状态')
    : !data?.enabled
      ? msg('usb_internet.off', '已关闭')
      : data.active
        ? data.host === 'android'
          ? msg('usb_internet.android', '通过 Android 联网')
          : msg('usb_internet.mac', '通过 Mac 联网')
        : msg('usb_internet.waiting', '等待主机共享网络');
  return (
    <Group
      joined
      note={data && !data.via_usb ? msg('lan.usb_only', '只能通过 USB 连接修改') : undefined}
    >
      <Row label={label} description={loading ? undefined : status} loading={loading}>
        <Switch
          checked={data?.enabled}
          label={label}
          disabled={busy || stale || !data?.via_usb}
          action="toggle-usb-internet"
          onChange={(enabled) =>
            model.resources.usb
              .mutate(() =>
                model.send<import('../types').USBData>('/api/network/usb-internet', {
                  method: 'PUT',
                  ...json({ enabled }),
                }),
              )
              .catch(report)
          }
        />
      </Row>
      <Text
        value={msg(
          'usb_internet.help',
          'Android：打开 Aico App。\nMac：运行 scripts/usb-internet-macos.sh start\niOS：暂不支持。',
        )}
        className="ds-group__note ds-usb-internet-help"
      />
    </Group>
  );
}

export function AdvancedPage(props: PageProps) {
  const { model, navigate } = props;
  const saver = useSettings(props, msg('ui.nav_advanced', '高级设置'));
  const keepWakeup = msg('config.fields.agent.keep_wakeup.label', '保持唤醒');
  const snapshot = useAtomValue(model.current);
  const lanResource = useAtomValue(model.resources.lan.view);
  const { data: lan, stale } = lanResource;
  const config = useAtomValue(model.resources.snapshot.view);
  const ota = useAtomValue(model.resources.ota.view);
  const [resetting, setResetting] = useState(false);
  const resetInFlight = useRef(false);
  const [rebootState, setRebootState] = useState<'idle' | 'checking' | 'sending' | 'scheduled'>(
    'idle',
  );
  const rebootDisabled = resetting || rebootState !== 'idle' || ota.data?.ota_update_running;
  const reboot = msg('advanced.reboot', '重启设备');
  const recovery = msg('advanced.reboot_recovery', '重启进入恢复模式');

  async function rebootNormally() {
    const confirmed = await confirmSheet({
      title: reboot,
      body: msg('advanced.reboot_body', '重启期间连接会断开，设备重新上线后页面会自动刷新。'),
      confirmLabel: reboot,
    });
    if (!confirmed) return;
    setRebootState('checking');
    try {
      // A poll started before confirmation can predate a newly queued update.
      const status = model.resources.ota;
      const version = status.version;
      await status.refresh({ force: true });
      const latest = model.store.get(status.view);
      if (
        status.version === version ||
        latest.stale ||
        latest.busy ||
        latest.data?.ota_update_running !== false
      ) {
        toast(msg('advanced.reboot_ota_blocked', '无法确认设备空闲，请在固件更新结束后重试。'));
        return;
      }
      await performRestart(APPLY_REBOOT);
    } finally {
      setRebootState('idle');
    }
  }

  async function rebootIntoRecovery() {
    const confirmed = await confirmSheet({
      title: recovery,
      body: msg(
        'advanced.reboot_recovery_body',
        '设备将进入 USB 刷机模式（Loader），不会清除数据。重新正常启动前，设置页面将无法访问。',
      ),
      confirmLabel: recovery,
      danger: true,
    });
    if (!confirmed) return;
    setRebootState('sending');
    expectRestart('recovery');
    try {
      await model.send('/api/device/reboot-recovery', { method: 'POST' });
      setRebootState('scheduled');
    } catch (error) {
      restartRequestFailed('recovery', error);
      setRebootState('idle');
      report(error);
    }
  }

  return (
    <div className="ds-screen">
      <Group>
        <Row
          leading={<IconTile name="file" />}
          label={msg('advanced.logs', '日志')}
          description={msg('advanced.logs_hint', '管理日志记录和导出')}
          chevron
          onPress={() => navigate('/advanced/logs')}
        />
        <Row
          leading={<IconTile name="code" />}
          label={msg('advanced.manual_config', '手动编辑配置')}
          description={msg('advanced.manual_config_hint', '编辑 Agent TOML 配置文件')}
          chevron
          onPress={() => navigate('/advanced/config')}
        />
        <Row
          leading={<IconTile name="terminal" />}
          label={msg('advanced.terminal', '终端')}
          description={
            !stale && lan?.password_set === false
              ? msg('advanced.terminal_password_required', '请先设置设备密码')
              : msg('advanced.terminal_hint', '设备命令行')
          }
          disabled={stale || !lan?.password_set}
          chevron
          onPress={() => {
            if (isEmbedded()) window.location.href = terminalUrl();
            else window.open(terminalUrl(), '_blank', 'noopener');
          }}
        />
        <Row
          leading={<IconTile name="wifi" />}
          label={msg('lan.title', '局域网访问')}
          loading={isInitialLoading(lanResource)}
          value={
            stale
              ? msg('status.state.unknown', '未知')
              : lan?.enabled
                ? msg('lan.on', '已开启')
                : msg('lan.off', '已关闭')
          }
          tone={!stale && lan?.enabled ? 'success' : undefined}
          chevron
          onPress={() => navigate('/advanced/lan')}
        />
        <Row
          leading={<IconTile name="remote" />}
          label={msg('remote.title', '远程访问')}
          chevron
          onPress={() => navigate('/advanced/tailscale')}
        />
        <Row
          leading={<IconTile name="lock" />}
          label={msg('lan.password', '设备密码')}
          loading={isInitialLoading(lanResource)}
          value={
            stale
              ? msg('status.state.unknown', '未知')
              : lan?.password_set
                ? msg('lan.password_set', '已设置')
                : msg('lan.password_unset', '未设置')
          }
          chevron
          onPress={() => navigate('/advanced/password')}
        />
        <Row
          leading={<IconTile name="link" />}
          label="MCP"
          loading={!snapshot.config && isInitialLoading(config)}
          value={
            !snapshot.config
              ? msg('status.state.unknown', '未知')
              : snapshot.config.agent?.mcp_enabled === false
                ? msg('lan.off', '已关闭')
                : msg('lan.on', '已开启')
          }
          tone={
            snapshot.config && snapshot.config.agent?.mcp_enabled !== false ? 'success' : undefined
          }
          chevron
          onPress={() => navigate('/advanced/mcp')}
        />
      </Group>
      <Group>
        {snapshot.config ? (
          <ConfigField
            section="agent"
            label={keepWakeup}
            description={msg(
              'config.fields.agent.keep_wakeup.help',
              '防止 Aico 在空闲时自动进入深度休眠。',
            )}
            field={{ key: 'keep_wakeup', widget: 'boolean' }}
            value={saver.config.agent?.keep_wakeup === true}
            save={(value) => saver.change('agent.keep_wakeup', { agent: { keep_wakeup: value } })}
          />
        ) : (
          <Row
            label={keepWakeup}
            value={msg('status.state.unknown', '未知')}
            loading={isInitialLoading(config)}
          />
        )}
        {snapshot.config && (
          <ValueField
            inline
            label={msg('config.fields.agent.sleep_idle_minutes.label', '空闲时间（分钟）')}
            description={msg(
              'config.fields.agent.sleep_idle_minutes.help',
              '关闭保持唤醒后，设备连续空闲多久会自动进入深度休眠。',
            )}
            saved={saver.config.agent?.sleep_idle_minutes ?? 1}
            inputMode="numeric"
            parse={(text) => {
              const minutes = Number(text);
              return Number.isSafeInteger(minutes) && minutes > 0 ? minutes : undefined;
            }}
            onCommit={(value) =>
              saver.change('agent.sleep_idle_minutes', { agent: { sleep_idle_minutes: value } })
            }
          />
        )}
      </Group>
      <USBInternet model={model} />
      {!model.local && (
        <Group>
          <Row
            label={reboot}
            disabled={rebootDisabled}
            loading={rebootState === 'checking'}
            onPress={rebootNormally}
          />
          <Row
            label={recovery}
            description={
              rebootState === 'scheduled'
                ? msg(
                    'advanced.reboot_recovery_started',
                    '已请求进入恢复模式。正常启动后，页面会自动刷新。',
                  )
                : msg('advanced.reboot_recovery_hint', '通过 USB 刷写固件（Loader 模式）')
            }
            disabled={rebootDisabled}
            loading={rebootState === 'sending'}
            onPress={rebootIntoRecovery}
          />
        </Group>
      )}
      {!model.local && (
        <Group
          note={
            snapshot.factory_reset_warnings?.length
              ? msg(
                  'config.reset_custom_warning',
                  '恢复出厂已完成。部分自定义文件未能确认归属，请检查原先配置的存储位置。',
                )
              : undefined
          }
        >
          <Row
            labelTone="danger"
            leading={<Icon name="alertBadge" className="ds-row__badge" />}
            label={msg('config.reset', '恢复出厂设置')}
            descriptionFlush
            description={msg(
              'config.reset_help',
              '清除用户配置、数据、Wi-Fi、代理、密码和授权，保留设备身份和当前固件。SD 卡仅清除 Aico 数据。重启后重新连接并设置。',
            )}
            action="reset-config"
            loading={resetting}
            disabled={rebootState !== 'idle'}
            onPress={
              resetting
                ? undefined
                : async () => {
                    if (resetInFlight.current) return;
                    if (
                      !(await confirmSheet({
                        title: msg('config.reset_confirm_title', '确认恢复出厂设置？'),
                        body: msg(
                          'config.reset_confirm_body',
                          '将清除板内用户数据、Wi-Fi、代理、密码和授权，以及已插入 SD 卡的 Aico 数据。其他 SD 文件保留。板子将重启并断开连接，此操作不可撤销。',
                        ),
                        danger: true,
                      }))
                    ) {
                      return;
                    }
                    resetInFlight.current = true;
                    setResetting(true);
                    expectRestart('reset');
                    try {
                      await model.send('/api/config/reset', {
                        method: 'POST',
                        headers: { 'Content-Type': 'application/json' },
                        body: JSON.stringify({ confirm: 'factory-reset' }),
                      });
                      // Tell the companion App to clear its local onboarding flag
                      // and reopen setup; a standalone browser ignores this.
                      postToHost({ type: 'aico_config_reset' });
                      toast(
                        msg(
                          'config.reset_done',
                          '恢复出厂请求已接受，板子将重启，请稍后重新连接并设置',
                        ),
                      );
                    } catch (error) {
                      const failure = apiError(error);
                      restartRequestFailed('reset', failure);
                      // A durable reset may need a manual reboot; still forget
                      // the previous setup on the companion app.
                      if (failure.reset_pending) {
                        postToHost({ type: 'aico_config_reset' });
                      }
                      toast(failure.message);
                    } finally {
                      resetInFlight.current = false;
                      setResetting(false);
                    }
                  }
            }
          />
        </Group>
      )}
    </div>
  );
}

export function StoragePage({ model }: PageProps) {
  const resource = useAtomValue(model.resources.storage.view);
  const { data, stale, busy } = resource;
  const loading = isInitialLoading(resource);
  const [fs, setFS] = useState('fat32');
  const [refreshing, setRefreshing] = useState(false);
  async function refreshStorage() {
    const storage = model.resources.storage;
    setRefreshing(true);
    try {
      const request = storage.refresh();
      const epoch = storage.epoch;
      await request;
      if (storage.epoch !== epoch) return;
      if (!model.store.get(storage.atom).stale) toast(msg('storage.refreshed', '存储状态已刷新。'));
    } finally {
      setRefreshing(false);
    }
  }
  const status = data || {};
  const internal = status.internal || {};
  const card = status.card || {};
  const formatting = status.format_job?.status === 'running';
  const mode =
    status.effective_mode === 1
      ? msg('storage.mode.emmc', '仅 eMMC')
      : status.effective_mode === 2
        ? msg('storage.mode.dual', '双存储')
        : msg('storage.mode.auto', '自动');
  const size = (value?: number) =>
    Number.isFinite(value) ? `${((value || 0) / 1e9).toFixed(1)} GB` : '—';
  async function operation(kind: 'format' | 'eject') {
    const format = kind === 'format';
    const title = format
      ? msg('storage.format_confirm_title', '格式化存储卡？')
      : msg('storage.eject_confirm_title', '安全弹出存储卡？');
    if (
      !(await confirmSheet({
        title,
        body: format
          ? `${resolve(msg('storage.format_warning', '此操作会清除存储卡上的所有数据。'))} ${fs.toUpperCase()}`
          : msg('storage.eject_confirm', '同步并卸载 SD 卡，以便安全取出？'),
        confirmLabel: format
          ? msg('storage.format_action', '格式化')
          : msg('storage.safe_eject', '安全弹出'),
        danger: format,
        action: `confirm-${kind}`,
      }))
    )
      return;
    try {
      const result = await model.resources.storage.mutate(
        () =>
          model.send<OperationResult>(`/api/storage/${kind}`, {
            method: 'POST',
            ...json(format ? { fs, confirm: 'format-sd-card' } : {}),
          }),
        () => null,
      );
      if (result.warning_code === 'storage_flush_failed')
        toast(
          msg('storage.ejected_with_warning', '存储卡已弹出，可以取出；部分待写入数据可能未保存。'),
        );
    } catch (error) {
      report(error);
    }
  }
  const used = (internal.total_bytes || 0) - (internal.free_bytes || 0);
  return (
    <div className="ds-screen">
      <Group
        caption={msg('storage.status_caption', '存储状态')}
        captionAction={
          <button
            type="button"
            className="ds-caption-action"
            data-action="refresh-storage"
            disabled={busy || refreshing}
            aria-busy={refreshing}
            onClick={refreshStorage}
          >
            <Text
              value={
                refreshing
                  ? msg('storage.loading', '正在加载存储状态…')
                  : msg('storage.refresh', '刷新状态')
              }
            />
          </button>
        }
      >
        {internal.available && (
          <div className="ds-meter-block">
            <div className="ds-meter">
              <div
                className="ds-meter__fill"
                style={{
                  width: `${Math.max(0, Math.min(100, (used / (internal.total_bytes || 1)) * 100))}%`,
                }}
              />
            </div>
            <div className="ds-meter__legend">
              <span>{t('storage.used', { size: size(used) })}</span>
              <span>{t('storage.remaining', { size: size(internal.free_bytes) })}</span>
            </div>
          </div>
        )}
        <Row
          label={msg('storage.total_space', '总空间')}
          value={size(internal.total_bytes)}
          loading={loading}
        />
        <Row
          label={msg('storage.available_space', '可用空间')}
          value={size(internal.free_bytes)}
          loading={loading}
        />
        {resource.error && <InlineStatus error message={resource.error} />}
      </Group>
      <Group caption={msg('storage.microsd_caption', 'microSD 设置')}>
        <Row
          className="ds-row--wrap"
          label={msg('storage.running_mode', '运行模式')}
          loading={loading}
          value={
            stale
              ? msg('status.state.unknown', '未知')
              : `${resolve(mode)} — ${resolve(card.mounted ? msg('storage.card_state_mounted', 'SD 卡已挂载') : card.present ? msg('storage.card_state_unusable', 'SD 卡不可用') : msg('storage.card_state_none', '未检测到 SD 卡'))}`
          }
        />
        <ChoiceRow
          className="ds-row--wrap"
          label={msg('storage.format_as', '格式化为')}
          options={FILESYSTEMS}
          selected={fs}
          onSelect={setFS}
          disabled={busy || formatting}
        />
        {formatting && (
          <InlineStatus message={msg('storage.format_in_progress', '正在格式化存储卡…')} />
        )}
        {status.format_job?.status === 'failed' && (
          <InlineStatus
            error
            message={status.format_job.error || msg('storage.format_failed', '格式化失败')}
          />
        )}
        <div className="ds-button-pair">
          <Button
            variant="danger-soft"
            block
            className="ds-btn ds-btn--danger-soft ds-btn--block ds-button-pair__item"
            action="format-card"
            disabled={stale || busy || formatting || !card.present}
            onClick={() => operation('format')}
          >
            <Text value={msg('storage.format_card', '格式化存储卡')} />
          </Button>
          <Button
            variant="accent-outline"
            block
            className="ds-btn ds-btn--accent-outline ds-btn--block ds-button-pair__item"
            action="eject-card"
            disabled={stale || busy || formatting || !card.mounted}
            onClick={() => operation('eject')}
          >
            <Text value={msg('storage.safe_eject', '安全弹出')} />
          </Button>
        </div>
        {status.last_warning && (
          <InlineStatus
            error
            message={msg(
              'storage.last_flush_warning',
              '此前存储卡同步失败，部分待写入数据可能未保存。',
            )}
          />
        )}
      </Group>
      <BackupPanel model={model} />
    </div>
  );
}

export function MCPPage({ model, navigate, header }: PageProps) {
  const resource = useAtomValue(model.resources.mcp.view);
  const { data, stale, busy } = resource;
  const [draft, setDraft] = useState('');
  const [error, setError] = useState('');
  const [installing, setInstalling] = useState(false);
  const [detailName, setDetailName] = useState<string | null>(null);
  const detail = data?.servers?.find((server) => server.name === detailName);
  async function change(name: string, method: 'PATCH' | 'DELETE', enabled?: boolean) {
    if (
      method === 'DELETE' &&
      !(await confirmSheet({
        title: name,
        body: msg('mcp.install_remove_help', 'Agent 将停止使用此服务并删除保存的连接配置。'),
        confirmLabel: msg('mcp.install_remove', '卸载'),
        danger: true,
      }))
    )
      return;
    try {
      await model.resources.mcp.mutate(
        () =>
          model.send(`/api/mcp/servers/${encodeURIComponent(name)}`, {
            method,
            ...(method === 'PATCH' ? json({ enabled }) : {}),
          }),
        () => null,
      );
      if (method === 'DELETE') setDetailName(null);
    } catch (failure) {
      report(failure);
    }
  }
  async function install(event: FormEvent) {
    event.preventDefault();
    setError('');
    try {
      const value = JSON.parse(draft);
      await model.resources.mcp.mutate(
        () => model.send('/api/mcp/servers', { method: 'POST', ...json(value) }),
        () => null,
      );
      setDraft('');
      setInstalling(false);
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
    }
  }
  return (
    <div className="ds-screen">
      <Group
        caption={msg('mcp.install_title', '给 Agent 安装 MCP')}
        note={msg(
          'mcp.install_help',
          '安装后 Agent 可调用服务提供的工具。点击服务可查看工具、启停、重连或卸载。',
        )}
      >
        {isInitialLoading(resource) && <Loading block />}
        {(data?.servers || []).map((server) => (
          <Row
            key={server.name}
            label={server.name}
            value={
              stale
                ? msg('status.state.unknown', '未知')
                : server.state === 'connected'
                  ? msg('mcp.install_connected', '已连接')
                  : !server.enabled
                    ? msg('mcp.install_disabled', '已停用')
                    : server.state === 'error'
                      ? msg('mcp.install_error', '连接失败')
                      : msg('mcp.install_disconnected', '待连接')
            }
            tone={
              server.state === 'error'
                ? 'danger'
                : server.state === 'connected'
                  ? 'success'
                  : 'muted'
            }
            description={
              server.error || `${server.transport || ''} · ${(server.tools || []).length} tools`
            }
            chevron
            onPress={busy ? undefined : () => setDetailName(server.name)}
          />
        ))}
        {resource.error && <InlineStatus error message={resource.error} />}
        <Row
          label={msg('mcp.install_add', '安装 MCP')}
          labelTone="accent"
          action="install-mcp-server"
          chevron
          onPress={busy ? undefined : () => setInstalling(true)}
        />
        <Row
          label={msg('mcp.install_refresh', '刷新连接状态')}
          action="refresh-mcp-servers"
          chevron
          onPress={busy ? undefined : () => void model.resources.mcp.refresh()}
        />
      </Group>
      {detail && (
        <Modal title={detail.name} onClose={() => setDetailName(null)} busy={busy}>
          <Group>
            <Row label={msg('mcp.install_enabled', '启用')}>
              <Switch
                label={msg('mcp.install_enabled', '启用')}
                checked={detail.enabled}
                disabled={busy || stale}
                onChange={(enabled) => change(detail.name, 'PATCH', enabled)}
              />
            </Row>
            {(detail.tools || []).map((tool) => (
              <Row key={tool} label={tool} descriptionTone="code" />
            ))}
          </Group>
          <div className="page__footer">
            <Button
              block
              disabled={busy || stale}
              onClick={() => change(detail.name, 'PATCH', true)}
            >
              <Text value={msg('mcp.install_reconnect', '重新连接')} />
            </Button>
            <Button block disabled={busy || stale} onClick={() => change(detail.name, 'DELETE')}>
              <Text value={msg('mcp.install_remove', '卸载')} />
            </Button>
          </div>
        </Modal>
      )}
      {installing && (
        <Modal
          title={msg('mcp.install_add', '安装 MCP')}
          onClose={() => setInstalling(false)}
          busy={busy}
        >
          <form onSubmit={install}>
            <Text
              value={msg(
                'mcp.install_paste',
                '粘贴服务提供方的 mcpServers JSON 配置。支持 stdio 和 Streamable HTTP；命令及其依赖须已安装在 Agent 所在设备。',
              )}
              className="ds-group__note"
            />
            <Text
              value={msg(
                'mcp.install_trust',
                '仅安装你信任的服务。stdio 命令会以 Agent 的权限在设备上运行。',
              )}
              className="ds-group__note"
            />
            <textarea
              className="ds-input"
              rows={12}
              value={draft}
              disabled={busy}
              onChange={(event) => setDraft(event.target.value)}
              autoComplete="off"
              spellCheck={false}
              aria-label={resolve(msg('mcp.install_config', 'MCP JSON 配置'))}
              placeholder='{"mcpServers":{"example":{"type":"http","url":"https://example.com/mcp"}}}'
            />
            {error && <InlineStatus error message={error} />}
            <div className="page__footer">
              <Button
                type="submit"
                block
                disabled={busy || !draft.trim()}
                action="install-mcp-submit"
              >
                <Text value={msg('mcp.install_connect', '安装并连接')} />
              </Button>
            </div>
          </form>
        </Modal>
      )}
      {!model.local && (
        <MCPTokensPanel
          model={model}
          navigate={navigate}
          header={header}
          route={{ path: '/advanced/mcp' }}
        />
      )}
    </div>
  );
}

export function LocalOverview({ model, navigate }: PageProps) {
  const snapshot = useAtomValue(model.current);
  const device = useAtomValue(model.resources.device.view);
  const mirror = useAtomValue(model.resources.mirroring.view);
  const config = useAtomValue(model.resources.snapshot.view);
  const [restored, setRestored] = useState(false);
  const status = device.data?.agent_status || {};
  const provider = snapshot.config?.model?.provider;
  useEffect(() => {
    if (mirror.stale || !mirror.data?.supported) setRestored(false);
  }, [mirror.stale, mirror.data?.supported]);
  return (
    <div className="ds-screen">
      <div className="basic-intro">
        <Text value={msg('local.title', '本机 Agent')} className="page__title" />
        <Text
          value={msg(
            'local.intro',
            '管理模型、对话和运行偏好。设置会保存到本机，并自动应用到正在运行的 Agent。',
          )}
          className="page__description"
        />
      </div>
      <QueryError error={config.error} retry={model.resources.snapshot.refresh} />
      <Group>
        <Row
          label={msg('advanced.agent_status', 'Agent 状态')}
          loading={isInitialLoading(device)}
          value={
            device.stale
              ? msg('status.state.unknown', '未知')
              : status.process_running && status.port_reachable
                ? msg('advanced.agent_running', '运行中')
                : msg('local.offline', '无法连接')
          }
          description={
            status.url ||
            (device.stale
              ? undefined
              : msg('local.offline_help', '可以保存配置；Agent 启动后会加载它。'))
          }
        />
        <Row
          label={msg('local.target', '当前目标设备')}
          value={status.device_type || '—'}
          loading={isInitialLoading(device)}
        />
      </Group>
      {mirror.data?.supported && (
        <Group>
          <Row
            label={msg('local.mirror_title', 'iPhone 镜像')}
            value={restored ? msg('local.mirror_restored', '会话已恢复，并已获取镜像画面。') : null}
          />
          {mirror.error && <InlineStatus error message={mirror.error} />}
          <Button
            disabled={mirror.busy || mirror.stale}
            onClick={async () => {
              setRestored(false);
              try {
                const result = await model.resources.mirroring.mutate(
                  () =>
                    model.send<MirroringData>('/api/device/iphone-mirroring/reconnect', {
                      method: 'POST',
                      ...json({}),
                    }),
                  () => null,
                );
                if (!result.ok || !result.restored || !result.screenshot_available)
                  throw new Error(result.code || 'capture_failed');
                setRestored(true);
              } catch (error) {
                report(error);
              }
            }}
          >
            <Text value={msg('local.mirror_reconnect', '恢复 iPhone 镜像连接')} />
          </Button>
        </Group>
      )}
      {snapshot.config_valid === false && (
        <Group>
          <InlineStatus
            error
            message={
              snapshot.config_errors?.map((error) => error.message).join('\n') ||
              msg('local.config_invalid', '配置需要修复')
            }
          />
        </Group>
      )}
      <Group>
        <Row
          label={msg('local.main_model', '当前主模型')}
          loading={!snapshot.config && isInitialLoading(config)}
          value={snapshot.config?.model?.model || '—'}
          description={provider}
          chevron
          onPress={() => navigate('/model/main')}
        />
        {snapshot.config?.model_providers?.[provider || '']?.type !== 'openai-codex' && (
          <Row
            label="API Key"
            loading={!snapshot.config && isInitialLoading(config)}
            value={
              !snapshot.config
                ? msg('status.state.unknown', '未知')
                : snapshot.config.model_providers?.[provider || '']?.has_api_key
                  ? msg('local.key_ready', '已配置')
                  : msg('local.key_missing', '未配置')
            }
            chevron
            onPress={() => navigate('/model/providers')}
          />
        )}
        <Row
          label={msg('local.config_file', '配置文件')}
          description={snapshot.paths?.agent_config}
        />
      </Group>
      {status.url && (
        <a
          className="local-agent-link"
          data-action="open-agent"
          href={status.url}
          target="_blank"
          rel="noreferrer"
        >
          <Text value={msg('local.open_agent', '打开 Agent 界面')} />
        </a>
      )}
      {status.terminal_url && (
        <a
          className="local-agent-link"
          data-action="open-terminal"
          href={status.terminal_url}
          target="_blank"
          rel="noreferrer"
        >
          <Text value={msg('local.open_terminal', '打开容器终端')} />
        </a>
      )}
      <div className="local-shortcuts">
        <Group>
          {LOCAL_ITEMS.filter((item) => item.route !== '/').map((item) => (
            <Row key={item.id} label={item.label} chevron onPress={() => navigate(item.route)} />
          ))}
        </Group>
      </div>
    </div>
  );
}
