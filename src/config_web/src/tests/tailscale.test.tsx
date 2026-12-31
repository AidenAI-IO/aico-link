import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { Provider } from 'jotai';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { TailscalePage } from '../pages/Tailscale';
import { OverlayHost } from '../components/overlays';
import { createDeviceState } from '../state/device';
import { applyLocale } from '../lib/i18n';
import type { TailscaleData } from '../types';

const devices: ReturnType<typeof createDeviceState>[] = [];
const status = (patch: Partial<TailscaleData> = {}): TailscaleData => ({
  installed: true,
  supported: true,
  enabled: false,
  can_connect: true,
  state: 'Stopped',
  peers: [],
  ...patch,
});
function mount(initial: TailscaleData, next = initial) {
  const send = vi.fn(async () => next);
  const model = createDeviceState(send);
  devices.push(model);
  model.resources.tailscale.publish(initial);
  const navigate = vi.fn();
  render(
    <Provider store={model.store}>
      <OverlayHost />
      <TailscalePage
        model={model}
        route={{ path: '/advanced/tailscale' }}
        header={vi.fn()}
        navigate={navigate}
      />
    </Provider>,
  );
  return { model, send, navigate };
}
beforeEach(() => applyLocale('en-US'));
afterEach(() => {
  cleanup();
  devices.splice(0).forEach((model) => model.dispose());
});

it('requires device security settings before connecting', () => {
  const app = mount(status({ can_connect: false }));
  const button = screen.getByRole('button', { name: 'Connect Tailscale' }) as HTMLButtonElement;
  expect(button.disabled).toBe(true);
  fireEvent.click(button);
  expect(app.send).not.toHaveBeenCalled();
  expect(
    screen.getByText(
      'Turn on local network access and set a device password before connecting. Remote access uses the same device password.',
    ),
  ).toBeTruthy();
});

it('explains unsupported firmware and hides the connect action', () => {
  mount(status({ supported: false, can_connect: false, state: 'NeedsFirmwareUpdate' }));
  expect(screen.getByText('Update the system firmware to enable remote access')).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Connect Tailscale' })).toBeNull();
});

it('starts enrollment and exposes the authorization link returned to the owner', async () => {
  const app = mount(
    status(),
    status({ enabled: true, state: 'NeedsLogin', login_url: 'https://login.tailscale.com/a/test' }),
  );
  fireEvent.click(screen.getByRole('button', { name: 'Connect Tailscale' }));
  await waitFor(() =>
    expect(screen.getByRole('link', { name: 'Log in to Tailscale' })).toBeTruthy(),
  );
  expect(app.send).toHaveBeenCalledWith('/api/network/tailscale/connect', { method: 'POST' });
  expect(screen.getByRole('link', { name: 'Log in to Tailscale' }).getAttribute('href')).toBe(
    'https://login.tailscale.com/a/test',
  );
});

it('shows IP access and distinguishes direct and relayed peers without a DNS link', () => {
  mount(
    status({
      state: 'Running',
      enabled: true,
      ipv4: '100.100.1.2',
      dns_name: 'board.test.ts.net',
      agent_url: 'http://100.100.1.2:8080/',
      settings_url: 'http://100.100.1.2/',
      peers: [
        { id: 'node-a', name: 'laptop', connection: 'direct' },
        { id: 'node-b', name: 'phone', connection: 'relay' },
      ],
    }),
  );
  expect(screen.getByRole('link', { name: 'http://100.100.1.2:8080/' }).getAttribute('href')).toBe(
    'http://100.100.1.2:8080/',
  );
  expect(screen.getByText('Direct')).toBeTruthy();
  expect(screen.getByText('Relay')).toBeTruthy();
  expect(screen.getByText('board.test.ts.net').closest('a')).toBeNull();
});

it('requires confirmation before disconnecting a remote session', async () => {
  const app = mount(status({ state: 'Running', enabled: true }));
  fireEvent.click(screen.getByRole('button', { name: 'Disconnect' }));
  await waitFor(() => expect(screen.getByRole('dialog')).toBeTruthy());
  expect(app.send).not.toHaveBeenCalled();
  const dialog = screen.getByRole('dialog');
  const confirm = [...dialog.querySelectorAll('button')].find(
    (button) => button.textContent === 'Confirm',
  );
  expect(confirm).toBeTruthy();
  fireEvent.click(confirm!);
  await waitFor(() =>
    expect(app.send).toHaveBeenCalledWith('/api/network/tailscale/disconnect', { method: 'POST' }),
  );
});
