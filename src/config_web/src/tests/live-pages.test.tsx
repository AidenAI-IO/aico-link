import {
  act,
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  within,
} from '@testing-library/react';
import type { ReactNode } from 'react';
import { Provider } from 'jotai';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Configuration, PageProps } from '../types';
import { createDeviceState, type DeviceState } from '../state/device';
import { AdvancedPage, USBInternet, MCPPage, LocalOverview } from '../pages/Device';
import { OTAPage } from '../pages/OTA';
import { WiFiDetail, WiFiPage } from '../pages/WiFi';
import { Navigation } from '../app/Navigation';
import { RequireConfig } from '../pages/Settings';
import { ValueField } from '../components/fields';
import { App } from '../app/App';
import { applyLocale } from '../lib/data';
import { APIError } from '../api/client';
import { AgentLogsPage } from '../pages/Advanced';
import { VoicePage } from '../pages/Voice';
import { SecurityPage } from '../pages/Security';
import { useSchema } from '../hooks/query';
import { ApplicationStatus } from '../components/ApplicationStatus';
import { SwipeRow } from '../components/SwipeRow';
import { OverlayHost } from '../components/overlays';
import * as apply from '../lib/apply';
import { clearExpectedRestart, useExpectedRestart } from '../lib/expectedRestart';
import * as wifiAPI from '../api/wifi';

vi.mock('../api/wifi', async (original) => ({
  ...(await original<object>()),
  scan: vi.fn(async () => [{ ssid: 'Cafe', secured: true }]),
}));
const models: DeviceState[] = [];
it.each([
  { profile: 'device', local: false, container: false },
  { profile: 'native', local: true, container: false },
  { profile: 'container', local: false, container: true },
])(
  'hides confirmed success while retaining unresolved application states ($profile)',
  async ({ local, container }) => {
    const value = model(
      async () => {
        throw new Error('Agent unavailable');
      },
      local,
      container,
    );
    const applied = {
      state: 'applied',
      applied: true,
      revision: 'two',
      persisted_revision: 'two',
    };
    value.resources.application.publish({ ...applied, revision: 'one' });
    mount(value, <ApplicationStatus model={value} />);
    expect(screen.getByText('已保存到本机，尚未应用到 Agent')).toBeTruthy();
    for (let poll = 0; poll < 2; poll++) {
      act(() => value.resources.application.publish({ ...applied }));
      expect(screen.queryByRole('status')).toBe(null);
    }
    act(() => value.resources.application.publish({ ...applied, state: 'pending', pending: true }));
    expect(screen.getByText('配置已保存，正在等待 Agent 应用')).toBeTruthy();
    act(() =>
      value.resources.application.publish({
        ...applied,
        state: 'reboot_required',
      }),
    );
    expect(screen.getByText('已保存，重启后生效')).toBeTruthy();
    if (local || container) expect(screen.queryByRole('button', { name: '重启设备' })).toBe(null);
    else expect(screen.getByRole('button', { name: '重启设备' })).toBeTruthy();
    act(() =>
      value.resources.application.publish({ ...applied, state: 'failed', error: 'Rejected' }),
    );
    // A failed apply reads as an error, with the Agent's reason under it.
    expect(screen.getByRole('alert').textContent).toBe('配置尚未生效，请检查 Agent 日志');
    expect(screen.getByText('Rejected').className).toBe('ds-inline-status__detail');
    expect(screen.getByRole('button', { name: '重试应用' })).toBeTruthy();
    act(() =>
      value.resources.application.publish({
        ...applied,
        state: 'failed',
        error:
          'agent config reload request failed: Post "http://127.0.0.1:8080/api/internal/config/reload": dial tcp 127.0.0.1:8080: connect: connection refused',
      }),
    );
    expect(screen.getByText('Agent 未运行或正在重启，暂时无法读取，请稍后重试。')).toBeTruthy();
    expect(screen.queryByText(/dial tcp/)).toBe(null);
    // A failed apply that still needs a reboot offers the reboot as well.
    act(() =>
      value.resources.application.publish({
        ...applied,
        state: 'failed',
        reboot_required: true,
        error: 'Rejected',
      }),
    );
    expect(screen.getByRole('button', { name: '重试应用' })).toBeTruthy();
    if (local || container) expect(screen.queryByRole('button', { name: '重启设备' })).toBe(null);
    else expect(screen.getByRole('button', { name: '重启设备' })).toBeTruthy();
    act(() => value.resources.application.publish(applied));
    expect(screen.queryByRole('status')).toBe(null);
    await act(() => value.resources.application.refresh());
    expect(screen.getByText('暂时无法确认配置状态；Agent 启动后会读取已保存的配置')).toBeTruthy();
  },
);
it('shares schema reads across concurrent consumers and route remounts, with retry after failure', async () => {
  let failed = true;
  const send = vi.fn(async () => {
    if (failed) throw new Error('schema offline');
    return { sections: [] };
  });
  const value = model(send);
  function SchemaView() {
    const query = useSchema(value);
    return (
      <button onClick={query.retry}>{query.error || (query.data ? 'ready' : 'loading')}</button>
    );
  }
  let view = mount(
    value,
    <>
      <SchemaView />
      <SchemaView />
    </>,
  );
  await act(flush);
  expect(send).toHaveBeenCalledTimes(1);
  expect(screen.getAllByText('schema offline')).toHaveLength(2);
  failed = false;
  fireEvent.click(screen.getAllByText('schema offline')[0]);
  await act(flush);
  expect(screen.getAllByText('ready')).toHaveLength(2);
  view.unmount();
  view = mount(value, <SchemaView />);
  await act(flush);
  expect(screen.getByText('ready')).toBeTruthy();
  expect(send).toHaveBeenCalledTimes(2);
  view.unmount();
});
const flush = async () => {
  for (let n = 0; n < 12; n++) await Promise.resolve();
};
function model(
  send: Parameters<typeof createDeviceState>[0] = async () => ({}),
  local = false,
  container = false,
) {
  const value = createDeviceState(send, { local, container });
  models.push(value);
  return value;
}
function props(value: DeviceState, path: string): PageProps {
  return {
    model: value,
    route: { path },
    navigate: vi.fn(),
    header: vi.fn(),
  };
}
function mount(value: DeviceState, node: ReactNode) {
  return render(<Provider store={value.store}>{node}</Provider>);
}
const modeTrigger = () => document.querySelector<HTMLElement>('[data-action="voice-mode"]')!;
const chooseMode = (label: string) => {
  fireEvent.click(modeTrigger());
  fireEvent.click(screen.getByRole('option', { name: new RegExp(`^${label}`) }));
};
const wifi = (ssid: string, networks = ['Home', 'Work']) => ({
  wifi_status: { connected: true, state: 'COMPLETED', ssid },
  wifi: { networks: networks.map((name) => ({ ssid: name, has_psk: true, proxy_mode: 'system' })) },
});
beforeEach(() => {
  vi.useFakeTimers();
  applyLocale('zh-CN', false);
  window.history.replaceState({}, '', '/');
});
afterEach(() => {
  cleanup();
  models.splice(0).forEach((value) => value.dispose());
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe('live React views', () => {
  it('saves only positive whole idle minutes from Advanced settings', async () => {
    const saved: number[] = [];
    const value = model(async (path, options) => {
      if (path === '/api/config/plan') return { apply: 'live' };
      if (path === '/api/config' && options?.method === 'PATCH')
        saved.push(JSON.parse(String(options.body)).config.agent.sleep_idle_minutes);
      return { config: { agent: { sleep_idle_minutes: saved.at(-1) } } };
    });
    value.store.set(value.config, { agent: {} });
    mount(value, <AdvancedPage {...props(value, '/advanced')} />);
    const input = screen.getByLabelText('空闲时间（分钟）') as HTMLInputElement;
    expect(input.value).toBe('1');
    for (const minutes of ['0', '1.5', '5']) {
      fireEvent.change(input, { target: { value: minutes } });
      fireEvent.blur(input);
      await act(flush);
    }
    expect(saved).toEqual([5]);
    expect(input.value).toBe('5');
  });

  it('saves Keep wakeup live and restores the confirmed value on failure', async () => {
    let keep = false;
    const value = model(async (path, options) => {
      if (path === '/api/config/plan') return { apply: 'live' };
      if (path === '/api/config' && options?.method === 'PATCH') {
        if (keep) throw new Error('offline');
        keep = JSON.parse(String(options.body)).config.agent.keep_wakeup;
      }
      return { config: { agent: { keep_wakeup: keep } } };
    });
    value.store.set(value.config, { agent: {} });
    mount(value, <AdvancedPage {...props(value, '/advanced')} />);
    const control = screen.getByRole('switch', { name: '保持唤醒' });
    expect(control.getAttribute('aria-checked')).toBe('false');
    fireEvent.click(control);
    await act(flush);
    expect(keep).toBe(true);
    expect(control.getAttribute('aria-checked')).toBe('true');
    fireEvent.click(control);
    await act(flush);
    expect(control.getAttribute('aria-checked')).toBe('true');
  });

  it('checks for updates after reboot confirmation even with an older poll in flight', async () => {
    applyLocale('en-US', false);
    const restart = vi.spyOn(apply, 'performRestart').mockResolvedValue(true);
    const send = vi
      .fn()
      .mockImplementationOnce(() => new Promise(() => {}))
      .mockResolvedValue({ ota_update_running: true });
    const value = model(send);
    value.resources.ota.publish({ ota_update_running: false });
    mount(
      value,
      <>
        <AdvancedPage {...props(value, '/advanced')} />
        <OverlayHost />
      </>,
    );
    const reboot = screen.getByRole('button', { name: 'Reboot' });
    fireEvent.click(reboot);
    void value.resources.ota.refresh();
    await act(flush);
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Reboot' }));
    await act(flush);
    expect(reboot.getAttribute('aria-disabled')).toBe('true');
    expect(value.store.get(value.resources.ota.view).data?.ota_update_running).toBe(true);
    expect(restart).not.toHaveBeenCalled();
  });

  it('confirms recovery separately from a normal reboot and allows retry on failure', async () => {
    applyLocale('en-US', false);
    const restart = vi.spyOn(apply, 'performRestart').mockResolvedValue(true);
    const send = vi
      .fn()
      .mockResolvedValueOnce({ ota_update_running: false })
      .mockRejectedValueOnce(Object.assign(new APIError('Update in progress'), { status: 409 }))
      .mockResolvedValue({});
    const value = model(send);
    mount(
      value,
      <>
        <AdvancedPage {...props(value, '/advanced')} />
        <OverlayHost />
      </>,
    );
    const reboot = screen.getByRole('button', { name: 'Reboot' });
    const recovery = screen.getByRole('button', { name: /Reboot into recovery/ });
    fireEvent.click(reboot);
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Reboot' }));
    await act(flush);
    expect(restart).toHaveBeenCalledWith('reboot');
    send.mockClear();
    fireEvent.click(recovery);
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Cancel' }));
    await act(flush);
    expect(send).not.toHaveBeenCalled();

    async function confirmRecovery() {
      fireEvent.click(recovery);
      const dialog = within(screen.getByRole('dialog'));
      fireEvent.click(dialog.getByRole('button', { name: 'Reboot into recovery' }));
      await act(flush);
    }
    const expected = renderHook(() => useExpectedRestart());
    await confirmRecovery();
    expect(screen.getByText('Update in progress')).toBeTruthy();
    expect(expected.result.current).toBeNull();
    await confirmRecovery();
    expect(expected.result.current).toBe('recovery');
    act(() => clearExpectedRestart());
    expect(restart).toHaveBeenCalledTimes(1);
    expect(send).toHaveBeenCalledTimes(2);
    expect(send).toHaveBeenLastCalledWith('/api/device/reboot-recovery', { method: 'POST' });
    expect(reboot.getAttribute('aria-disabled')).toBe('true');
    expect(recovery.getAttribute('aria-disabled')).toBe('true');
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it.each([
    { name: 'accepted', error: null, expected: 'reset' },
    { name: 'without a reply', error: new Error('Failed to fetch'), expected: 'reset' },
    {
      name: 'already pending',
      error: Object.assign(new APIError('queued'), { status: 409, reset_pending: true }),
      expected: 'reset',
    },
    {
      name: 'refused',
      error: Object.assign(new APIError('busy'), { status: 409 }),
      expected: null,
    },
  ])('expects a restart after a factory reset unless it is refused: $name', async (test) => {
    applyLocale('en-US', false);
    const value = model(async (path) => {
      if (path === '/api/config/reset' && test.error) throw test.error;
      return {};
    });
    mount(
      value,
      <>
        <AdvancedPage {...props(value, '/advanced')} />
        <OverlayHost />
      </>,
    );
    const expected = renderHook(() => useExpectedRestart());
    fireEvent.click(document.querySelector('[data-action="reset-config"]')!);
    fireEvent.click(within(screen.getByRole('dialog')).getAllByRole('button')[0]);
    await act(flush);
    expect(expected.result.current).toBe(test.expected);
    act(() => clearExpectedRestart());
  });

  it('only opens the terminal while a device password is confirmed', () => {
    const open = vi.spyOn(window, 'open').mockImplementation(() => null);
    const value = model();
    const lan = { enabled: false, via_usb: true, min_length: 6 };
    mount(value, <AdvancedPage {...props(value, '/advanced')} />);
    const terminal = screen.getByRole('button', { name: /终端/ });

    expect(terminal.getAttribute('aria-disabled')).toBe('true');
    expect(within(terminal).queryByText('请先设置设备密码')).toBeNull();
    act(() => value.resources.lan.publish({ ...lan, password_set: false }));
    expect(terminal.getAttribute('aria-disabled')).toBe('true');
    expect(within(terminal).getByText('请先设置设备密码')).toBeTruthy();
    expect(terminal.tabIndex).toBe(-1);
    fireEvent.click(terminal);
    fireEvent.keyDown(terminal, { key: 'Enter' });
    expect(open).not.toHaveBeenCalled();

    act(() => value.resources.lan.publish({ ...lan, password_set: true }));
    expect(terminal.hasAttribute('aria-disabled')).toBe(false);
    expect(within(terminal).getByText('设备命令行')).toBeTruthy();
    fireEvent.click(terminal);
    expect(open).toHaveBeenCalledWith(expect.stringMatching(/\/webtty\/$/), '_blank', 'noopener');

    act(() => value.resources.lan.publish({ ...lan, password_set: false }));
    expect(terminal.getAttribute('aria-disabled')).toBe('true');
    fireEvent.click(terminal);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it.each([
    { usb: true, clear: false },
    { usb: true, clear: true },
    { usb: false, clear: false },
    { usb: false, clear: true },
  ])(
    'requires the current password only outside USB (USB=$usb, clear=$clear)',
    async ({ usb, clear }) => {
      const status = { enabled: true, password_set: true, via_usb: usb, min_length: 6 };
      const send = vi.fn(async () => ({ ...status, password_set: !clear }));
      const value = model(send);
      value.resources.lan.publish(status);
      mount(value, <SecurityPage model={value} password />);
      fireEvent.click(screen.getByRole('button', { name: clear ? '清除密码' : /修改密码/ }));
      const dialog = within(screen.getByRole('dialog'));
      const current = dialog.queryByLabelText('当前密码');
      if (usb) expect(current).toBe(null);
      else expect(current).toBeTruthy();
      if (!clear) {
        fireEvent.change(dialog.getByLabelText('输入新密码'), {
          target: { value: 'new-password' },
        });
        fireEvent.change(dialog.getByLabelText('再次输入密码'), {
          target: { value: 'new-password' },
        });
      }
      const submit = dialog.getByRole('button', { name: clear ? '清除密码' : '保存' });
      if (current) {
        fireEvent.click(submit);
        await act(flush);
        expect(send).not.toHaveBeenCalled();
        fireEvent.change(current, { target: { value: 'old-password' } });
      }
      fireEvent.click(submit);
      await act(flush);
      expect(send).toHaveBeenCalledWith(
        clear ? '/api/security/password' : '/api/security/lan-access',
        expect.objectContaining({
          method: clear ? 'DELETE' : 'PUT',
          body: JSON.stringify({
            ...(!clear ? { password: 'new-password' } : {}),
            ...(!usb ? { current_password: 'old-password' } : {}),
          }),
        }),
      );
      expect(screen.queryByRole('dialog')).toBe(null);
    },
  );

  it('lists the LAN addresses only while LAN access is on', () => {
    const value = model();
    const lan = { enabled: false, password_set: true, via_usb: true };
    const addresses = [
      { interface: 'wlan0', ip: '192.168.1.23' },
      { interface: 'eth0', ip: '10.0.0.5' },
    ];
    value.resources.lan.publish({ ...lan, addresses });
    mount(value, <SecurityPage model={value} />);
    expect(screen.queryByText('http://192.168.1.23')).toBeNull();
    act(() => value.resources.lan.publish({ ...lan, enabled: true, addresses }));
    expect(screen.getByText('http://192.168.1.23')).toBeTruthy();
    expect(screen.getByText('http://10.0.0.5')).toBeTruthy();
    expect(screen.getByText('有线网络')).toBeTruthy();
    act(() => value.resources.lan.publish({ ...lan, enabled: true, addresses: [] }));
    expect(screen.getByText('未连接到局域网')).toBeTruthy();
    act(() => value.resources.lan.publish({ ...lan, enabled: true }));
    expect(screen.queryByText('访问地址')).toBeNull();
  });

  it('keeps delete reachable by keyboard while retaining swipe presentation', () => {
    const remove = vi.fn();
    const open = vi.fn();
    const view = render(
      <SwipeRow onDelete={remove}>
        <button onClick={open}>Provider</button>
      </SwipeRow>,
    );
    const action = screen.getByRole('button', { name: '删除' });
    expect(action.tabIndex).toBe(0);
    act(() => action.focus());
    expect(view.container.querySelector<HTMLElement>('.ds-swipe__content')?.style.transform).toBe(
      'translateX(-80px)',
    );
    const provider = screen.getByRole('button', { name: 'Provider' });
    act(() => provider.focus());
    fireEvent.click(provider, { detail: 0 });
    expect(open).toHaveBeenCalledOnce();
    act(() => action.focus());
    fireEvent.click(provider, { detail: 1 });
    expect(open).toHaveBeenCalledOnce();
    expect(view.container.querySelector<HTMLElement>('.ds-swipe__content')?.style.transform).toBe(
      '',
    );
    fireEvent.click(action);
    expect(remove).toHaveBeenCalledOnce();
  });
  it('offers screen video only on the selected capable model', async () => {
    const value = model(async () => ({
      sections: [
        {
          name: 'voice_model_providers',
          fields: [
            { key: 'model' },
            {
              key: 'screen_video',
              label: 'Screen video',
              widget: 'boolean',
              visibleWhen: {
                all: [
                  { field: 'voice_model_providers.type', op: 'eq', value: 'openai' },
                  { field: 'voice_model_providers.model', op: 'eq', value: 'video-model' },
                ],
              },
            },
          ],
        },
      ],
    }));
    const select = (id: string, enabled: boolean) =>
      value.store.set(value.config, {
        agent: { input_mode: 'realtime' },
        voice_model: { provider: 'demo' },
        voice_model_providers: { demo: { type: 'openai', model: id, screen_video: enabled } },
      });
    select('video-model', false);
    mount(value, <VoicePage {...props(value, '/voice')} />);
    await act(flush);
    const checked = () => screen.getByRole('switch').getAttribute('aria-checked');
    expect(checked()).toBe('false');
    act(() => select('video-model', true));
    expect(checked()).toBe('true');
    act(() => select('audio-only', true));
    expect(screen.queryByRole('switch')).toBe(null);
  });
  it('keeps a voice model visible on schema failure and retries without implying a fixed provider', async () => {
    let failed = true;
    const value = model(async () => {
      if (failed) throw new Error('schema unavailable');
      return { sections: [{ name: 'voice_model_providers', fields: [{ key: 'model' }] }] };
    });
    value.store.set(value.config, {
      agent: { input_mode: 'realtime' },
      voice_model: { provider: 'demo' },
      voice_model_providers: { demo: { type: 'openai', model: 'saved-model' } },
    });
    mount(value, <VoicePage {...props(value, '/voice')} />);
    await act(flush);
    expect(screen.getByText('saved-model')).toBeTruthy();
    expect(screen.queryByText('由提供商决定')).toBe(null);
    failed = false;
    fireEvent.click(screen.getByRole('button', { name: '重试' }));
    await act(flush);
    expect(screen.getByDisplayValue('saved-model')).toBeTruthy();
  });
  it.each<{ mode: string; config: Configuration }>([
    { mode: 'realtime', config: { agent: { input_mode: 'stt' } } },
    {
      mode: 'realtime',
      config: {
        agent: { input_mode: 'stt' },
        voice_model: { provider: 'qwen', has_api_key: false },
        voice_model_providers: { qwen: { type: 'qwen', model: 'qwen-audio-4.0-realtime-preview' } },
      },
    },
    {
      mode: 'stt',
      config: { agent: { input_mode: 'realtime' }, stt: { provider: 'speech' } },
    },
  ])('previews $mode immediately without persisting the selection', async ({ mode, config }) => {
    const send = vi.fn(async () => ({ sections: [] }));
    const value = model(send);
    value.store.set(value.config, config);
    const page = props(value, '/voice');
    mount(value, <VoicePage {...page} />);
    await act(flush);
    send.mockClear();
    chooseMode(mode === 'stt' ? '经典模式' : '实时模式');
    expect(page.navigate).not.toHaveBeenCalled();
    await act(flush);
    expect(value.store.get(value.voiceMode)).toBe(mode);
    expect(value.store.get(value.config)?.agent?.input_mode).toBe(config.agent?.input_mode);
    expect(screen.getByText(/此模式尚未启用/).closest('[role="status"]')).toBeTruthy();
    expect(modeTrigger().textContent).toContain(mode === 'stt' ? '经典模式' : '实时模式');
  });
  it('offers the modes in one menu, most recommended first', () => {
    const value = model();
    value.store.set(value.config, { agent: { input_mode: 'realtime' } });
    mount(value, <VoicePage {...props(value, '/voice')} />);
    expect(screen.queryAllByRole('option')).toHaveLength(0);
    fireEvent.click(modeTrigger());
    const options = screen.getAllByRole('option');
    expect(options.map((option) => option.dataset.action)).toEqual([
      'voice-mode-realtime',
      'voice-mode-skydive',
      'voice-mode-stt',
    ]);
    expect(document.activeElement).toBe(options[0]);
    fireEvent.keyDown(options[0], { key: 'End' });
    expect(document.activeElement).toBe(options[2]);
    fireEvent.click(options[2]);
    expect(value.store.get(value.voiceMode)).toBe('stt');
    expect(document.activeElement).toBe(modeTrigger());
  });
  it.each([
    { container: false, mode: 'skydive', label: 'Skydive' },
    { container: false, mode: 'realtime', label: '实时模式' },
    { container: true, mode: 'realtime', label: '实时模式' },
    { container: false, mode: 'stt', label: '经典模式' },
    { container: true, mode: 'stt', label: '经典模式' },
  ])(
    'applies the configured $mode preview only on request (container: $container)',
    async ({ container, mode, label }) => {
      let config: Configuration = {
        agent: { input_mode: mode === 'stt' ? 'realtime' : 'stt' },
        model: { provider: 'personal' },
        model_providers: { personal: { type: 'openai-codex' } },
        voice_model: { provider: 'demo' },
        voice_model_providers: { demo: { type: 'qwen', has_api_key: true } },
        stt: { provider: 'speech' },
        tts: { provider: 'classic-only-voice' },
        tts_providers: { 'classic-only-voice': { type: 'ekho' } },
      };
      let finish!: (result: unknown) => void;
      const send = vi.fn(async (path: string, options?: RequestInit) => {
        if (path === '/api/models/openai-codex/login') {
          const body = JSON.parse(String(options?.body));
          const connected = body.action === 'status' && body.record === 'personal';
          return { connected, skydive_eligible: connected };
        }
        if (path === '/api/config/schema') return { sections: [] };
        if (path === '/api/config/plan')
          return new Promise((resolve) => {
            finish = resolve;
          });
        if (path === '/api/config') {
          if (options?.method === 'PATCH') {
            const patch = JSON.parse(String(options.body)).config;
            config = { ...config, agent: { ...config.agent, ...patch.agent } };
          }
          return { config, config_valid: true, apply: 'live' };
        }
        return { state: 'applied' };
      });
      window.history.replaceState({}, '', '/voice');
      const value = model(send, false, container);
      mount(value, <App model={value} />);
      await act(flush);
      expect(screen.queryByRole('button', { name: '应用' })).toBe(null);
      chooseMode(label);
      await act(flush);
      expect(screen.queryByText(/classic-only-voice/) !== null).toBe(mode === 'stt');
      expect(send.mock.calls.some(([, options]) => options?.method === 'PATCH')).toBe(false);
      const apply = screen.getByRole('button', { name: '应用' }) as HTMLButtonElement;
      fireEvent.click(apply);
      expect(apply.disabled).toBe(true);
      fireEvent.click(apply);
      await act(async () => {
        finish({ apply: 'live' });
        await flush();
      });
      expect(send.mock.calls.filter(([path]) => path === '/api/config/plan')).toHaveLength(1);
      const writes = send.mock.calls.filter(([, options]) => options?.method === 'PATCH');
      expect(writes).toHaveLength(1);
      expect(JSON.parse(String(writes[0][1]?.body))).toEqual({
        config: { agent: { input_mode: mode } },
      });
      expect(value.store.get(value.config)?.agent?.input_mode).toBe(mode);
      expect(screen.queryByRole('button', { name: '应用' })).toBe(null);
    },
  );
  it('keeps incomplete voice previews disabled and rejects an invalid mode without persisting', async () => {
    const config: Configuration = {
      agent: { input_mode: 'stt' },
      model: { provider: 'personal' },
      model_providers: { personal: { type: 'openai-codex' } },
    };
    const send = vi.fn(async (path: string) => {
      if (path === '/api/models/openai-codex/login')
        return { connected: true, skydive_eligible: false };
      if (path === '/api/config') return { config, config_valid: true };
      if (path === '/api/config/schema') return { sections: [] };
      if (path === '/api/config/plan')
        throw { status: 400, error: 'Invalid realtime configuration' };
      return { state: 'applied' };
    });
    window.history.replaceState({}, '', '/voice');
    const value = model(send);
    mount(value, <App model={value} />);
    await act(flush);
    chooseMode('Skydive');
    await act(flush);
    expect(screen.getByText(/付费 ChatGPT 订阅/)).toBeTruthy();
    expect((screen.getByRole('button', { name: '应用' }) as HTMLButtonElement).disabled).toBe(true);
    chooseMode('实时模式');
    const apply = screen.getByRole('button', { name: '应用' }) as HTMLButtonElement;
    expect(apply.disabled).toBe(true);
    fireEvent.click(apply);
    act(() =>
      value.store.set(value.config, {
        ...config,
        voice_model: { provider: 'demo' },
        voice_model_providers: { demo: { type: 'qwen', has_api_key: true } },
      }),
    );
    expect(apply.disabled).toBe(false);
    fireEvent.click(apply);
    await act(flush);
    expect(screen.getByText('Invalid realtime configuration')).toBeTruthy();
    expect(value.store.get(value.config)?.agent?.input_mode).toBe('stt');
    expect(value.store.get(value.voiceMode)).toBe('realtime');
    expect(send.mock.calls.filter(([path]) => path === '/api/config')).toHaveLength(1);
    expect(apply.disabled).toBe(false);
  });
  it.each([false, true])(
    'retains the previewed voice mode across subpages and navigation without saving (container: %s)',
    async (container) => {
      const config: Configuration = {
        agent: { input_mode: 'stt' },
        voice_model: { provider: 'demo' },
        voice_model_providers: {
          demo: { type: 'qwen', has_api_key: true, model: 'realtime-model' },
        },
        stt: { provider: 'speech' },
        tts: { provider: 'voice' },
      };
      const send = vi.fn(async (path: string, options?: RequestInit) => {
        if (options?.method) throw new Error('preview must not write');
        if (path === '/api/config') return { config, config_valid: true };
        if (path === '/api/config/schema')
          return { sections: [{ name: 'voice_model_providers', fields: [{ key: 'model' }] }] };
        return { state: 'applied' };
      });
      window.history.replaceState({}, '', '/voice');
      const value = model(send, false, container);
      const view = mount(value, <App model={value} />);
      await act(flush);
      chooseMode('实时模式');
      const selected = () => expect(modeTrigger().textContent).toContain('实时模式');
      expect(screen.getByDisplayValue('realtime-model')).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: '提供商 demo (Qwen Live)' }));
      await act(flush);
      expect(screen.getByText('提供商')).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: '返回' }));
      await act(flush);
      selected();
      fireEvent.click(view.container.querySelector('[data-action="open-model"]')!);
      await act(flush);
      fireEvent.click(view.container.querySelector('[data-action="open-voice"]')!);
      await act(flush);
      selected();
      await act(() => value.resources.snapshot.refresh());
      selected();
      chooseMode('经典模式');
      fireEvent.click(view.container.querySelector('[data-action="open-stt-providers"]')!);
      await act(flush);
      fireEvent.click(screen.getByRole('button', { name: '返回' }));
      await act(flush);
      expect(modeTrigger().textContent).toContain('经典模式');
      expect(send.mock.calls.some(([, options]) => options?.method)).toBe(false);
      expect(value.store.get(value.config)?.agent?.input_mode).toBe('stt');
      chooseMode('实时模式');
      selected();
      view.unmount();
      const fresh = model(send, false, container);
      fresh.store.set(fresh.config, config);
      mount(fresh, <VoicePage {...props(fresh, '/voice')} />);
      expect(modeTrigger().textContent).toContain('经典模式');
    },
  );
  it.each([false, true])(
    'applies a previewed mode only after credentials are saved (container: %s)',
    async (container) => {
      let config: Configuration = {
        agent: { input_mode: 'stt' },
        voice_model: { provider: 'demo' },
        voice_model_providers: { demo: { type: 'qwen', has_api_key: false } },
      };
      const send = vi.fn(async (path: string, options?: RequestInit) => {
        if (path === '/api/config/plan') return { apply: 'live' };
        if (path === '/api/config' && options?.method === 'PATCH') {
          const patch = JSON.parse(String(options.body)).config;
          if (patch.voice_model_providers)
            config = {
              ...config,
              voice_model_providers: { demo: { type: 'qwen', has_api_key: true } },
            };
          if (patch.agent) config = { ...config, agent: patch.agent };
          return { config, state: 'applied', apply: 'live' };
        }
        if (path === '/api/config') return { config, config_valid: true };
        if (path === '/api/config/schema')
          return {
            sections: [
              { name: 'voice_model_providers', fields: [{ key: 'api_key', secret: true }] },
            ],
          };
        return { state: 'applied' };
      });
      window.history.replaceState({}, '', '/voice');
      const value = model(send, false, container);
      mount(value, <App model={value} />);
      await act(flush);
      chooseMode('实时模式');
      fireEvent.click(screen.getByRole('button', { name: '提供商 demo (Qwen Live)' }));
      await act(flush);
      fireEvent.click(screen.getByRole('button', { name: 'demo (Qwen Live)' }));
      await act(flush);
      expect(send.mock.calls.some(([, options]) => options?.method)).toBe(false);
      expect(screen.queryByText('删除配置')).toBe(null);
      fireEvent.change(screen.getByLabelText('实时语音 API 密钥'), {
        target: { value: 'test-key' },
      });
      fireEvent.click(screen.getByRole('button', { name: '保存' }));
      await act(flush);
      expect(value.store.get(value.config)?.agent?.input_mode).toBe('realtime');
      expect(send.mock.calls.filter(([, options]) => options?.method === 'PATCH')).toHaveLength(2);
    },
  );
  it.each([
    { name: 'a new provider with its key', query: 'type=openai', key: 'new-key', switches: true },
    { name: 'a new provider without a key', query: 'type=openai', url: 'https://x.example' },
    { name: 'a saved provider that is not in use', query: 'name=spare', key: 'new-key' },
  ])('switches to a voice provider only when it is added: $name', async (test) => {
    const config = {
      agent: { input_mode: 'realtime' },
      voice_model: { provider: 'demo' },
      voice_model_providers: {
        demo: { type: 'qwen', has_api_key: true },
        spare: { type: 'gemini', has_api_key: true },
      } as Record<string, Record<string, unknown>>,
    };
    const patches: Record<string, unknown>[] = [];
    const value = model(async (path, options) => {
      if (path === '/api/config/plan') return { apply: 'live' };
      if (path === '/api/config/schema')
        return {
          sections: [
            {
              name: 'voice_model_providers',
              fields: [{ key: 'api_key', secret: true }, { key: 'base_url' }],
            },
          ],
        };
      if (options?.method === 'PATCH') {
        const patch = JSON.parse(String(options.body)).config;
        patches.push(patch);
        for (const [name, record] of Object.entries(patch.voice_model_providers || {})) {
          const { api_key, ...rest } = record as Record<string, unknown>;
          config.voice_model_providers[name] = {
            has_api_key: false,
            ...config.voice_model_providers[name],
            ...rest,
            ...(api_key ? { has_api_key: true } : {}),
          };
        }
        if (patch.voice_model) config.voice_model = patch.voice_model;
        return { config: { ...config }, state: 'applied', apply: 'live' };
      }
      if (path === '/api/config') return { config, config_valid: true };
      return { state: 'applied' };
    });
    window.history.replaceState({}, '', `/voice/providers/edit?kind=realtime&${test.query}`);
    mount(value, <App model={value} />);
    await act(flush);
    const [key, url] = document.querySelectorAll<HTMLInputElement>('.ds-form-card input');
    if (test.key) fireEvent.change(key, { target: { value: test.key } });
    if (test.url) fireEvent.change(url, { target: { value: test.url } });
    fireEvent.click(screen.getByRole('button', { name: '保存' }));
    await act(flush);
    await act(flush);
    expect(patches[0]).toHaveProperty('voice_model_providers');
    expect(patches.some((patch) => 'voice_model' in patch)).toBe(!!test.switches);
    expect(config.voice_model.provider).toBe(test.switches ? 'openai' : 'demo');
  });
  it.each(['name=local', 'type=tinyasr'])(
    'prevents activating a missing TinyASR bundle from %s',
    async (query) => {
      const value = model(async (path) => {
        if (path === '/api/config/schema')
          return {
            sections: [
              {
                name: 'stt_providers',
                fields: [{ key: 'type', enum: [{ value: 'openai-whisper' }] }],
              },
            ],
          };
        return {
          config: {
            agent: { input_mode: 'stt' },
            stt: { provider: 'cloud' },
            stt_providers: { cloud: { type: 'openai-whisper' }, local: { type: 'tinyasr' } },
          },
          config_valid: true,
        };
      });
      window.history.replaceState({}, '', `/voice/providers/edit?kind=stt&${query}`);
      mount(value, <App model={value} />);
      await act(flush);
      expect(screen.getByText(/TinyASR 辅助程序或模型缺失/)).toBeTruthy();
      expect(screen.queryByRole('button', { name: /保存|设为当前提供商/ })).toBeNull();
      if (query === 'name=local') {
        expect(screen.getByRole('button', { name: '删除配置' })).toBeTruthy();
      }
    },
  );
  it('uses the system proxy by default and restores focus when dismissing the join sheet', async () => {
    const value = model();
    value.publishWiFi(wifi('Home'));
    const view = mount(value, <WiFiPage {...props(value, '/wifi')} />);
    await act(flush);
    const cafe = view.container.querySelector<HTMLElement>('[data-action="wifi-network-Cafe"]')!;
    cafe.focus();
    fireEvent.click(cafe);
    fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' });
    expect(screen.queryByRole('dialog')).toBe(null);
    expect(document.activeElement).toBe(cafe);
    const connect = vi
      .spyOn(wifiAPI, 'connect')
      .mockResolvedValue({ ok: true, failureReason: '', payload: {} });
    fireEvent.click(cafe);
    fireEvent.change(screen.getByLabelText('密码'), { target: { value: 'password123' } });
    expect(screen.queryByRole('switch', { name: '直连' })).toBe(null);
    fireEvent.click(screen.getByRole('button', { name: '加入网络' }));
    await act(flush);
    expect(connect).toHaveBeenCalledWith(expect.objectContaining({ proxyMode: 'system' }));
  });
  it('waits for overlapping gateway saves before enabling updates', async () => {
    const plans: Array<() => void> = [];
    const send = vi.fn(async (path: string, options?: RequestInit) => {
      if (path === '/api/config/plan')
        return new Promise((resolve) => plans.push(() => resolve({ apply: 'live' })));
      if (options?.method === 'PATCH') return { apply: 'live' };
      return { config: { ota: { gateway_url: 'https://mirror.example' } } };
    });
    const value = model(send);
    value.store.set(value.config, { ota: { gateway_url: 'https://ota.aico.link' } });
    value.resources.otaLogs.publish({ ota_update_running: false });
    value.resources.ota.publish({ ota_update_running: false });
    mount(value, <OTAPage {...props(value, '/firmware')} />);
    const input = screen.getByDisplayValue('https://ota.aico.link');
    fireEvent.change(input, { target: { value: 'https://first.example' } });
    fireEvent.blur(input);
    fireEvent.change(input, { target: { value: 'https://mirror.example' } });
    fireEvent.blur(input);
    const start = screen.getByRole('button', { name: '检查并安装更新' }) as HTMLButtonElement;
    expect(start.disabled).toBe(true);
    await act(async () => {
      plans[0]();
      await flush();
    });
    expect(start.disabled).toBe(true);
    await act(async () => {
      plans[1]();
      await flush();
    });
    const patch = send.mock.calls.find(([, options]) => options?.method === 'PATCH');
    expect(JSON.parse(String(patch?.[1]?.body))).toEqual({
      config: { ota: { gateway_url: 'https://mirror.example' } },
    });
    expect(start.disabled).toBe(false);
  });
  it('uses live OTA activity to block a duplicate start without interpreting an old log as current', () => {
    const value = model();
    value.resources.otaLogs.publish({ ota_update_running: false, ota_log: { log: '' } });
    value.resources.ota.publish({ ota_update_running: true });
    mount(value, <OTAPage {...props(value, '/firmware')} />);
    expect(
      (screen.getByRole('button', { name: '检查并安装更新' }) as HTMLButtonElement).disabled,
    ).toBe(true);
  });
  it('collapses matching OTA timeouts while retaining other failures until each read recovers', async () => {
    const value = model(async (path) => {
      if (path === '/api/device/firmware') throw new Error('Firmware unavailable');
      return new Promise(() => {});
    });
    const { ota, otaLogs, firmware } = value.resources;
    mount(value, <OTAPage {...props(value, '/firmware')} />);
    await act(async () => {
      const reads = [ota.refresh(), otaLogs.refresh(), firmware.refresh()];
      await vi.advanceTimersByTimeAsync(8000);
      await Promise.all(reads);
    });
    const alert = () => screen.getByRole('alert').textContent;
    expect(alert()).toBe('请求超时，请稍后重试。\nFirmware unavailable');
    act(() => ota.publish({ ota_update_running: false }));
    expect(alert()).toBe('请求超时，请稍后重试。\nFirmware unavailable');
    act(() => otaLogs.publish({ ota_update_running: false }));
    expect(alert()).toBe('Firmware unavailable');
    act(() => firmware.publish({ firmware: {} }));
    expect(screen.queryByRole('alert')).toBeNull();
  });
  it('summarizes a timed-out firmware check without changing its diagnostic log', () => {
    const value = model();
    const detail = 'Get "https://example.org/latest": context deadline exceeded';
    const log = `message="ota check: start"\n${detail}\nupdate_exited exit_code=1`;
    value.resources.otaLogs.publish({ ota_update_running: false, ota_log: { log } });
    const view = mount(value, <OTAPage {...props(value, '/firmware')} />);
    expect(screen.getByRole('alert').textContent).toBe('检查更新超时，请检查网络后重试。');
    view.unmount();
    mount(value, <OTAPage {...props(value, '/firmware/log')} logOnly />);
    expect(screen.getByText(/context deadline exceeded/).textContent).toBe(log);
  });
  it('keeps unread summaries loading independently until their observations arrive', async () => {
    const responses = new Map<string, (data: unknown) => void>();
    const value = model((path) => new Promise((resolve) => responses.set(path, resolve)));
    const view = mount(value, <App model={value} />);
    await act(flush);
    const rows = (name: string) => [
      ...view.container.querySelectorAll<HTMLElement>(`[data-action="open-${name}"]`),
    ];
    for (const name of ['wifi', 'voice', 'storage', 'firmware']) {
      expect(rows(name).length).toBeGreaterThan(0);
      rows(name).forEach((row) => expect(row.getAttribute('aria-busy')).toBe('true'));
    }
    expect(screen.queryByText(/暂时无法确认配置状态/)).toBe(null);
    expect(screen.queryByText('未连接')).toBe(null);
    const row = rows('wifi')[0];
    row.focus();
    await act(async () => {
      responses.get('/api/config')!({ config: { agent: { input_mode: 'realtime' } } });
      await flush();
    });
    expect(rows('voice')[0].textContent).toContain('实时模式');
    expect(rows('wifi')[0].getAttribute('aria-busy')).toBe('true');
    const home = wifi('Home');
    await act(async () => {
      responses.get('/api/network/wifi/status')!({
        ...home,
        wifi_status: { ...home.wifi_status, ipv4_ready: false },
      });
      responses.get('/api/storage/status')!({ card: { present: true, mounted: true } });
      responses.get('/api/device/firmware')!({ firmware: { current_version: 'new-version' } });
      responses.get('/api/config/application')!({ state: 'applied' });
      responses.get('/api/ota/status?logs=0')!({ ota_update_running: false });
      await flush();
    });
    expect(rows('wifi')[0]).toBe(row);
    expect(row.textContent).toContain('等待 IPv4 网络');
    act(() => {
      value.publishWiFi({
        ...home,
        wifi_status: { ...home.wifi_status, ip_address: '192.0.2.10', ipv4_ready: true },
      });
    });
    expect(document.activeElement).toBe(row);
    expect(row.textContent).toContain('已连接');
    expect(rows('storage')[0].textContent).toContain('已连接');
    expect(rows('firmware')[0].textContent).toContain('new-version');
    expect(view.container.querySelector('.ds-loading')).toBe(null);
  });
  it.each([
    {
      name: 'USB',
      page: (value: DeviceState) => <USBInternet model={value} />,
      resource: 'usb' as const,
      premature: '无法读取状态',
      failure: '无法读取状态',
    },
    {
      name: 'Agent status and logs',
      page: (value: DeviceState) => <AgentLogsPage {...props(value, '/advanced/logs/agent')} />,
      resource: 'device' as const,
      premature: '未运行',
      failure: '未知',
    },
    {
      name: 'OTA logs',
      page: (value: DeviceState) => <OTAPage {...props(value, '/firmware/log')} logOnly />,
      resource: 'otaLogs' as const,
      premature: '还没有更新记录',
      failure: '未知',
    },
    {
      name: 'Wi-Fi summary',
      page: (value: DeviceState) => <Navigation model={value} navigate={vi.fn()} path="/" />,
      resource: 'wifi' as const,
      premature: '未连接',
      failure: '未知',
    },
  ])('distinguishes initial loading from a failed $name read', async (test) => {
    const value = model(async () => {
      throw new Error('read failed');
    });
    const view = mount(value, test.page(value));
    expect(view.container.querySelector('.ds-loading')).toBeTruthy();
    expect(screen.queryByText(test.premature)).toBe(null);
    await act(async () => {
      await value.resources[test.resource].refresh();
      await flush();
    });
    expect(screen.getAllByText(test.failure).length).toBeGreaterThan(0);
    if (test.resource === 'otaLogs' || test.resource === 'usb')
      expect(view.container.querySelector('.ds-loading')).toBe(null);
  });
  it('reports log read errors separately from log entries and retries on demand', async () => {
    let readable = false;
    const value = model(async () => ({
      agent_log: readable ? { log: 'Agent started' } : { error: 'Cannot read log' },
    }));
    mount(value, <AgentLogsPage {...props(value, '/advanced/logs/agent')} />);
    await act(flush);
    expect(screen.getByRole('alert').textContent).toBe('Cannot read log');
    expect(screen.queryByText('暂无日志')).toBeNull();
    readable = true;
    fireEvent.click(screen.getByRole('button', { name: '重试' }));
    await act(flush);
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.getByText('Agent started')).toBeTruthy();
  });
  it('waits for local configuration before declaring an API key missing', () => {
    const value = model(undefined, true);
    const view = mount(value, <LocalOverview {...props(value, '/')} />);
    expect(screen.queryByText('未配置')).toBe(null);
    expect(view.container.querySelector('.ds-loading')).toBeTruthy();
    act(() =>
      value.publishSave({
        config: {
          model: { provider: 'demo' },
          model_providers: { demo: { type: 'openai', has_api_key: true } },
        },
      }),
    );
    expect(screen.getByText('已配置')).toBeTruthy();
    expect(screen.queryByText('未配置')).toBe(null);
  });
  it('waits for the speaker query before showing an empty enrollment list', async () => {
    let profiles!: (data: unknown) => void;
    const value = model((path) =>
      path === '/api/speaker/profiles'
        ? new Promise((resolve) => {
            profiles = resolve;
          })
        : Promise.resolve(path === '/api/speaker/status' ? { gate_enabled: false } : {}),
    );
    value.publishSave({ config: { agent: { input_mode: 'stt' } } });
    const view = mount(value, <VoicePage {...props(value, '/voice')} />);
    await act(flush);
    const panel = view.container.querySelector('[data-action="speaker-panel"]')!;
    expect(panel.querySelector('.ds-loading')).toBeTruthy();
    expect(screen.queryByText('还没有声纹')).toBe(null);
    await act(async () => {
      profiles({ profiles: [] });
      await flush();
    });
    expect(screen.getByText('还没有声纹')).toBeTruthy();
    expect(panel.querySelector('.ds-loading')).toBe(null);
  });
  it.each([false, true])(
    'shares PC voice, memory and logs with the editors (container: %s)',
    async (container) => {
      window.history.replaceState({}, '', '/voice');
      const value = model(
        async (path) =>
          path === '/api/config'
            ? { config: { agent: { input_mode: 'stt' } } }
            : path === '/api/device/status'
              ? { agent_status: { classic_voice_enabled: false } }
              : { state: 'applied' },
        !container,
        container,
      );
      const view = mount(value, <App model={value} />);
      await act(flush);
      expect(view.container.querySelector('[data-action="voice-mode-realtime"]')).toBeTruthy();
      expect(screen.getByText(/当前容器未启用 Classic 语音/)).toBeTruthy();
      expect(view.container.querySelector('[data-action="speaker-panel"]')).toBe(null);
      fireEvent.click(view.container.querySelector('[data-action="open-memory"]')!);
      await act(flush);
      fireEvent.click(screen.getByRole('button', { name: /屏幕记忆保留期/ }));
      expect(screen.getByRole('dialog')).toBeTruthy();
      expect(screen.getByRole('button', { name: '永久' })).toBeTruthy();
      fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' });
      expect(screen.queryByRole('dialog')).toBe(null);
      expect(view.container.querySelector('[data-action="reset-memory"]')).toBeTruthy();
      // Screen memory is a board feature; the PC agent offers only the
      // proactive feed switch, without phone-bound frequency or sources.
      expect(screen.queryByRole('switch', { name: '屏幕记忆' })).toBe(null);
      expect(screen.getByRole('switch', { name: '主动动态' })).toBeTruthy();
      expect(screen.queryByText('通知频率')).toBe(null);
      expect(screen.queryByText('可使用的手机数据')).toBe(null);
      fireEvent.click(view.container.querySelector('[data-action="open-logs"]')!);
      await act(flush);
      expect(view.container.querySelector('[data-action="export-logs"]')).toBeTruthy();
    },
  );
  it('updates published Agent and optional container terminal links from shared observations', () => {
    const value = model(undefined, false, true);
    value.resources.device.publish({ agent_status: { url: 'http://127.0.0.1:51278' } });
    mount(value, <LocalOverview {...props(value, '/')} />);
    const link = screen.getByRole('link', { name: '打开 Agent 界面' });
    expect(link.getAttribute('href')).toBe('http://127.0.0.1:51278');
    expect(screen.queryByRole('link', { name: '打开容器终端' })).toBe(null);
    act(() =>
      value.resources.device.publish({
        agent_status: {
          url: 'http://127.0.0.1:51279',
          terminal_url: 'http://127.0.0.1:51279/webtty/',
        },
      }),
    );
    expect(screen.getByRole('link', { name: '打开 Agent 界面' })).toBe(link);
    expect(link.getAttribute('href')).toBe('http://127.0.0.1:51279');
    expect(screen.getByRole('link', { name: '打开容器终端' }).getAttribute('href')).toBe(
      'http://127.0.0.1:51279/webtty/',
    );
    act(() => value.resources.device.publish({ agent_status: { url: 'http://127.0.0.1:51279' } }));
    expect(screen.queryByRole('link', { name: '打开容器终端' })).toBe(null);
  });
  it('keeps the focused USB switch while its confirmed status changes', () => {
    const value = model();
    value.resources.usb.publish({ enabled: true, via_usb: true, active: false });
    mount(value, <USBInternet model={value} />);
    const control = screen.getByRole('switch');
    control.focus();
    act(() => {
      value.resources.usb.publish({ enabled: true, via_usb: true, active: true, host: 'android' });
    });
    expect(screen.getByRole('switch')).toBe(control);
    expect(document.activeElement).toBe(control);
    expect(screen.getByText('通过 Android 联网')).toBeTruthy();
  });
  it('preserves Wi-Fi row controls through reordering and join-sheet credentials through polls', async () => {
    const value = model();
    value.publishWiFi(wifi('Home'));
    const view = mount(value, <WiFiPage {...props(value, '/wifi')} />);
    await act(flush);
    const home = () =>
      view.container.querySelector<HTMLElement>('[data-action="wifi-network-Home"]')!;
    const row = home();
    row.focus();
    expect(screen.queryByRole('button', { name: /^Home 网络信息/ })).toBe(null);
    act(() => value.publishWiFi(wifi('Work')));
    expect(home()).toBe(row);
    expect(document.activeElement).toBe(row);
    expect(screen.getByRole('button', { name: /^Home 网络信息/ })).toBeTruthy();
    const cafe = view.container.querySelector<HTMLElement>('[data-action="wifi-network-Cafe"]')!;
    cafe.focus();
    fireEvent.click(cafe);
    const password = screen.getByLabelText('密码') as HTMLInputElement;
    fireEvent.change(password, { target: { value: 'my-password' } });
    password.focus();
    act(() => value.publishWiFi(wifi('Cafe', ['Home', 'Work', 'Cafe'])));
    expect(screen.getByLabelText('密码')).toBe(password);
    expect(password.value).toBe('my-password');
    expect(document.activeElement).toBe(password);
    fireEvent.keyDown(password, { key: 'Escape' });
    expect(screen.queryByRole('dialog')).toBe(null);
  });
  it('restores the equivalent control when a network changes group with focus in the list', async () => {
    const value = model();
    value.publishWiFi(wifi('Home'));
    const view = mount(value, <WiFiPage {...props(value, '/wifi')} />);
    await act(flush);
    const cafe = view.container.querySelector<HTMLElement>('[data-action="wifi-network-Cafe"]')!;
    cafe.focus();
    act(() => value.publishWiFi(wifi('Cafe', ['Home', 'Cafe'])));
    const replacement = view.container.querySelector<HTMLElement>(
      '[data-action="wifi-network-Cafe"]',
    )!;
    expect(replacement).not.toBe(cafe);
    expect(document.activeElement).toBe(replacement);
  });
  it('adopts newly saved proxy settings without erasing a typed URL draft', () => {
    const value = model();
    value.publishWiFi(wifi('Home'));
    const page = props(value, '/wifi/Home');
    page.route.params = { ssid: 'Home' };
    mount(value, <WiFiDetail {...page} />);
    fireEvent.click(screen.getByRole('switch', { name: '配置代理' }));
    const input = screen.getByLabelText('代理 URL') as HTMLInputElement;
    fireEvent.change(input, { target: { value: 'http://draft:8080' } });
    act(() =>
      value.publishWiFi({
        ...wifi('Home'),
        wifi: { networks: [{ ssid: 'Home', proxy_mode: 'proxy', proxy_url: 'http://saved:8080' }] },
      }),
    );
    expect(input.value).toBe('http://draft:8080');
    expect(screen.getByRole('switch').getAttribute('aria-checked')).toBe('true');
  });
  it('restores system proxy mode when the saved-network proxy is disabled', async () => {
    const value = model();
    value.publishWiFi({
      ...wifi('Home'),
      wifi: { networks: [{ ssid: 'Home', proxy_mode: 'proxy', proxy_url: 'http://saved:8080' }] },
    });
    const page = props(value, '/wifi/Home');
    page.route.params = { ssid: 'Home' };
    const connect = vi
      .spyOn(wifiAPI, 'connect')
      .mockResolvedValue({ ok: true, failureReason: '', payload: {} });
    mount(value, <WiFiDetail {...page} />);

    expect(screen.queryByRole('switch', { name: '直连' })).toBe(null);
    fireEvent.click(screen.getByRole('switch', { name: '配置代理' }));
    await act(flush);

    expect(connect).toHaveBeenCalledWith(
      expect.objectContaining({ proxyMode: 'system', proxyUrl: '' }),
    );
  });
  it('updates navigation summaries from shared storage, firmware and saved configuration', () => {
    const value = model();
    value.resources.storage.publish({ card: { present: false, mounted: false } });
    value.resources.firmware.publish({ firmware: { current_version: 'old' } });
    const view = mount(value, <Navigation model={value} navigate={vi.fn()} path="/" />);
    act(() => {
      value.resources.storage.publish({ card: { present: true, mounted: true } });
      value.resources.firmware.publish({ firmware: { current_version: 'new-version' } });
      value.publishSave({
        config: { agent: { input_mode: 'realtime' } },
        revision: 'new',
        state: 'applied',
      });
    });
    expect(view.container.querySelector('[data-action="open-storage"]')!.textContent).toContain(
      '已连接',
    );
    expect(view.container.querySelector('[data-action="open-voice"]')!.textContent).toContain(
      '实时模式',
    );
    expect(view.container.querySelector('[data-action="open-firmware"]')!.textContent).toContain(
      'new-version',
    );
  });
  it('continues polling after an idle OTA log mounts and discovers an external update', async () => {
    let running = false;
    const value = model(async (path) =>
      path === '/api/ota/status'
        ? {
            ota_update_running: running,
            ota_log: { log: running ? 'message="ota check: start"' : '' },
          }
        : {},
    );
    value.activate('/firmware/log');
    mount(value, <OTAPage {...props(value, '/firmware/log')} logOnly />);
    await act(flush);
    expect(screen.getByText('还没有更新记录')).toBeTruthy();
    running = true;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2000);
    });
    expect(screen.getByText('message="ota check: start"')).toBeTruthy();
  });
  it('retains open MCP details and installation JSON while server status refreshes', () => {
    const value = model();
    value.resources.mcp.publish({
      servers: [{ name: 'demo', state: 'disconnected', enabled: true, tools: [] }],
    });
    mount(value, <MCPPage {...props(value, '/advanced/mcp')} />);
    fireEvent.click(screen.getByRole('button', { name: /demo/ }));
    const details = screen.getByRole('dialog');
    act(() =>
      value.resources.mcp.publish({
        servers: [{ name: 'demo', state: 'connected', enabled: true, tools: ['search'] }],
      }),
    );
    expect(screen.getByRole('dialog')).toBe(details);
    expect(screen.getByText('search')).toBeTruthy();
    fireEvent.keyDown(details, { key: 'Escape' });
    fireEvent.click(screen.getByRole('button', { name: '安装 MCP' }));
    const input = screen.getByLabelText('MCP JSON 配置') as HTMLTextAreaElement;
    fireEvent.change(input, { target: { value: '{"mcpServers":{' } });
    input.focus();
    act(() => value.resources.mcp.publish({ servers: [] }));
    expect(input.value).toBe('{"mcpServers":{');
    expect(document.activeElement).toBe(input);
  });
  it('keeps MCP details closed when an uninstalled server is installed again', async () => {
    const server = { name: 'demo', state: 'connected', enabled: true, tools: [] };
    let servers = [server];
    const value = model(
      async (path, options) => {
        if (options?.method === 'DELETE') {
          servers = [];
          return { ok: true };
        }
        if (path === '/api/mcp/servers') return { servers };
        return { state: 'applied' };
      },
      false,
      true,
    );
    value.activate('/advanced/mcp');
    await act(flush);
    mount(
      value,
      <>
        <OverlayHost />
        <MCPPage {...props(value, '/advanced/mcp')} />
      </>,
    );
    fireEvent.click(screen.getByRole('button', { name: /demo/ }));
    fireEvent.click(screen.getByRole('button', { name: '卸载' }));
    await act(flush);
    fireEvent.click(screen.getAllByRole('button', { name: '卸载' }).at(-1)!);
    await act(flush);
    expect(screen.queryByRole('dialog')).toBe(null);
    servers = [server];
    await act(() => value.resources.mcp.refresh());
    expect(screen.getByRole('button', { name: /demo/ })).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBe(null);
  });
  it('retries snapshot failure and keeps the editor mounted on later observations', async () => {
    let offline = true;
    const value = model(async () => {
      if (offline) throw new Error('device offline');
      return { config: {} };
    });
    await value.start();
    const page = props(value, '/model');
    mount(
      value,
      <RequireConfig props={page}>
        <ValueField label="draft" saved="" onCommit={async () => 'saved'} />
      </RequireConfig>,
    );
    expect(screen.getByText('device offline')).toBeTruthy();
    offline = false;
    fireEvent.click(screen.getByText('重试'));
    await act(flush);
    const input = screen.getByLabelText('draft') as HTMLInputElement;
    fireEvent.change(input, { target: { value: 'unsaved' } });
    input.focus();
    act(() =>
      value.publishSave({
        config: { model: { model: 'external' } },
        state: 'applied',
        revision: 'two',
      }),
    );
    expect(screen.getByLabelText('draft')).toBe(input);
    expect(input.value).toBe('unsaved');
  });
  it('keeps local mobile shortcuts available during configuration read failure', async () => {
    const value = model(async () => {
      throw new Error('cannot read TOML');
    }, true);
    await value.start();
    mount(value, <LocalOverview {...props(value, '/')} />);
    expect(screen.getByText('cannot read TOML')).toBeTruthy();
    expect(screen.getByText('模型设置')).toBeTruthy();
    expect(screen.getByText('日志')).toBeTruthy();
  });
});
