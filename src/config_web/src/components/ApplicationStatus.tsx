import type { DeviceState } from '../state/device';
import type { ApplicationData } from '../types';
import { useAtomValue } from 'jotai';
import { msg } from '../lib/i18n';
import { toast } from './overlays';
import { postToHost } from '../lib/host';
import { confirmRestart, performRestart } from '../lib/apply';
import { Button, InlineStatus, Text } from './ui';
import { Loading } from './Loading';
import { isInitialLoading } from '../state/resource';
import { requestErrorText } from '../lib/requestErrors';

export function ApplicationStatus({ model }: { model: DeviceState }) {
  const state = useAtomValue(model.resources.application.view);
  const { data, stale, busy } = state;
  const loading = isInitialLoading(state);
  const unapplied =
    data?.persisted_revision !== undefined && data.persisted_revision !== data.revision;
  let label = msg(
    'local.apply_unavailable',
    '暂时无法确认配置状态；Agent 启动后会读取已保存的配置',
  );
  if (!stale && data) {
    if (data.state === 'failed' || data.error || data.ok === false)
      label = msg('local.apply_failed', '配置尚未生效，请检查 Agent 日志');
    else if (data.pending || data.state === 'pending')
      label = msg('local.apply_pending', '配置已保存，正在等待 Agent 应用');
    else if (data.reboot_required || data.state === 'reboot_required')
      label = msg('apply.saved_pending_restart', '已保存，重启后生效');
    else if (unapplied) label = msg('local.saved_unapplied', '已保存到本机，尚未应用到 Agent');
    else if (data.applied || data.state === 'applied') label = msg('local.applied', '配置已生效');
  }
  const failed = !stale && (data?.state === 'failed' || data?.error || data?.ok === false);
  const retry = () =>
    model.resources.application
      .mutate(() =>
        model.send<ApplicationData>('/api/config', {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ config: {} }),
        }),
      )
      .catch((error: Error) => toast(error.message));
  if (
    (!model.local && loading) ||
    (!stale &&
      (data?.applied || data?.state === 'applied') &&
      !failed &&
      !unapplied &&
      !data?.pending &&
      !data?.reboot_required &&
      !['pending', 'reboot_required'].includes(data?.state || ''))
  )
    return null;
  const rebootNeeded =
    !model.local && !stale && (data?.reboot_required || data?.state === 'reboot_required');
  const reboot = (variant: 'quiet' | 'status') => (
    <Button
      variant={variant}
      onClick={async () => {
        if (await confirmRestart('reboot')) await performRestart('reboot');
      }}
    >
      <Text value={msg('config.reboot_action', '重启设备')} />
    </Button>
  );
  // A failed apply reads as an error, like the other inline errors: the
  // summary in the error colour, the Agent's reason under it, retry beside it.
  // Shown as plain caption text it looked like the neutral states above.
  // A save can fail to apply and still need a reboot, so offer both.
  if (failed)
    return (
      <div className="local-application local-application--failed">
        <InlineStatus
          error
          message={label}
          action={
            <div className="local-application__actions">
              <Button variant="status" disabled={busy} onClick={retry}>
                <Text value={msg('config.apply_retry', '重试应用')} />
              </Button>
              {rebootNeeded && reboot('status')}
            </div>
          }
        >
          {data.error && <p className="ds-inline-status__detail">{requestErrorText(data.error)}</p>}
        </InlineStatus>
      </div>
    );
  return (
    <div className="local-application" role="status" aria-live="polite">
      {loading ? <Loading /> : <Text value={label} />}
      {rebootNeeded && reboot('quiet')}
    </div>
  );
}

export function announcePage(title: string) {
  postToHost({
    type: 'aico_config_save_state',
    title,
    dirty: false,
    apply: 'live',
    action_label: '',
  });
}
