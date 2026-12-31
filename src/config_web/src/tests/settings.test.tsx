import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useState } from 'react';
import { Provider } from 'jotai';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { createDeviceState } from '../state/device';
import type { Configuration, PageProps, Transport } from '../types';
import {
  DecisionPage,
  MainModelPage,
  ModelPicker,
  ProviderForm,
  recordLabel,
  selectModel,
} from '../pages/Models';
import { BackupPanel } from '../pages/Backup';
import { makeRestoreArchive, maintenanceSession } from './restore';
import { BasicPage, ConversationPage, MemoryPage } from '../pages/Settings';
import { VoicePage } from '../pages/Voice';
import { RawConfigPage } from '../pages/Advanced';
import { ValueField } from '../components/fields';
import { ChoiceRow, Dropdown } from '../components/choices';
import { OverlayHost, Modal, confirmSheet, showProgress, toast } from '../components/overlays';
import { useSettings } from '../hooks/settings';
import { applyLocale } from '../lib/i18n';
const flush = async () => {
  for (let index = 0; index < 15; index++) await Promise.resolve();
};
function setup(send: Transport, config: import('../types').Configuration = {}) {
  const model = createDeviceState(send);
  model.publishSave({ config });
  const props: PageProps = {
    model,
    route: { path: '/model/decision' },
    header: vi.fn(),
    navigate: vi.fn(),
  };
  return {
    model,
    props,
    mount: (node: React.ReactNode) =>
      render(
        <Provider store={model.store}>
          <OverlayHost />
          {node}
        </Provider>,
      ),
  };
}
beforeEach(() => {
  localStorage.clear();
  applyLocale('en-US');
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
it('keeps invalid inline values associated with their field', () => {
  const commit = vi.fn();
  render(
    <ValueField
      label="Context window"
      saved={0}
      parse={() => undefined}
      onCommit={commit}
      inline
    />,
  );
  const input = screen.getByRole('textbox', { name: 'Context window' });
  fireEvent.change(input, { target: { value: '-1' } });
  fireEvent.blur(input);
  const error = screen.getByRole('alert');
  expect(error.textContent).toBe('Enter a valid value.');
  expect(input.getAttribute('aria-invalid')).toBe('true');
  expect(input.getAttribute('aria-describedby')).toBe(error.id);
  expect(input.closest('.ds-row--editable')?.parentElement?.parentElement).toBe(
    error.parentElement,
  );
  expect(commit).not.toHaveBeenCalled();
  fireEvent.change(input, { target: { value: '0' } });
  expect(screen.queryByRole('alert')).toBeNull();
  expect(input.getAttribute('aria-invalid')).toBe('false');
  expect(input.hasAttribute('aria-describedby')).toBe(false);
});

it('blocks open dropdown choices when disabled and allows them again when enabled', () => {
  const select = vi.fn();
  const picker = (disabled: boolean) => (
    <Dropdown
      label="Provider"
      selected="first"
      options={[
        { value: 'first', label: 'First' },
        { value: 'second', label: 'Second' },
      ]}
      onSelect={select}
      disabled={disabled}
    />
  );
  const view = render(picker(false));
  fireEvent.click(screen.getByRole('button', { name: 'Provider First' }));
  view.rerender(picker(true));
  const second = screen.getByRole('option', { name: 'Second' });
  expect((second as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(second);
  expect(select).not.toHaveBeenCalled();
  view.rerender(picker(false));
  fireEvent.click(second);
  expect(select).toHaveBeenCalledWith('second');
});
it('supports keyboard navigation in dropdown options', () => {
  render(
    <Dropdown
      label="Provider"
      selected="first"
      options={[
        { value: 'first', label: 'First' },
        { value: 'second', label: 'Second' },
        { value: 'third', label: 'Third' },
      ]}
      onSelect={vi.fn()}
    />,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Provider First' }));
  expect(document.activeElement).toBe(screen.getByRole('option', { name: 'First' }));
  fireEvent.keyDown(document.activeElement!, { key: 'ArrowDown' });
  expect(document.activeElement).toBe(screen.getByRole('option', { name: 'Second' }));
  fireEvent.keyDown(document.activeElement!, { key: 'End' });
  expect(document.activeElement).toBe(screen.getByRole('option', { name: 'Third' }));
  fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
  expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Provider First' }));
});
it('expires only the toast invocation that scheduled its timer', async () => {
  vi.useFakeTimers();
  render(<OverlayHost />);
  try {
    act(() => toast('Same message', { durationMs: 1000 }));
    await act(async () => vi.advanceTimersByTimeAsync(500));
    act(() => toast('Same message', { durationMs: 1000 }));
    await act(async () => vi.advanceTimersByTimeAsync(500));
    expect(screen.getByRole('status').textContent).toBe('Same message');
    await act(async () => vi.advanceTimersByTimeAsync(500));
    expect(screen.queryByRole('status')).toBe(null);
  } finally {
    vi.useRealTimers();
  }
});
it('saves only microphone sensitivity from the conversation page, defaulting to Low', async () => {
  const writes: Configuration[] = [];
  const audio = { has_board_mic: true, sample_rate: 16000 };
  const { props, mount, model } = setup(
    async (path, options) => {
      if (path === '/api/config/plan') return { apply: 'live' };
      if (options?.method === 'PATCH') {
        const config = JSON.parse(String(options.body)).config;
        writes.push(config);
        return { config: { audio: { ...audio, ...config.audio } }, apply: 'live' };
      }
      return {};
    },
    { audio },
  );
  mount(<ConversationPage {...props} />);
  fireEvent.click(screen.getByRole('button', { name: 'Microphone sensitivity Low' }));
  fireEvent.click(screen.getByRole('button', { name: 'Medium' }));
  await act(flush);
  expect(writes).toEqual([{ audio: { mic_sensitivity: 'medium' } }]);
  expect(screen.getByRole('button', { name: 'Microphone sensitivity Medium' })).toBeTruthy();
  act(() => model.publishSave({ config: { audio: { ...audio, has_board_mic: false } } }));
  expect(screen.queryByText('Microphone sensitivity')).toBeNull();
});
it('keeps staged choices through observations, restores focus and rolls back a rejected choice', async () => {
  let outcome: 'staged' | 'failed' = 'staged';
  const select = vi.fn(async () => outcome);
  const choices = [
    { value: 'first', label: 'First' },
    { value: 'second', label: 'Second' },
  ];
  const picker = (selected: string) => (
    <ChoiceRow label="Retention" selected={selected} options={choices} onSelect={select} />
  );
  const view = render(picker('first'));
  const trigger = screen.getByRole('button', { name: 'Retention First' });
  trigger.focus();
  fireEvent.click(trigger);
  fireEvent.click(screen.getByRole('button', { name: 'Second' }));
  await act(flush);
  expect(document.activeElement).toBe(trigger);
  view.rerender(picker('first'));
  expect(screen.getByRole('button', { name: 'Retention Second' })).toBe(trigger);
  view.rerender(picker('second'));
  view.rerender(picker('first'));
  expect(screen.getByRole('button', { name: 'Retention First' })).toBe(trigger);
  outcome = 'failed';
  fireEvent.click(trigger);
  fireEvent.click(screen.getByRole('button', { name: 'Second' }));
  await act(flush);
  expect(screen.getByRole('button', { name: 'Retention First' })).toBe(trigger);
  fireEvent.click(trigger);
  fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' });
  expect(screen.queryByRole('dialog')).toBe(null);
  expect(document.activeElement).toBe(trigger);
});
it('keeps a newer draft focused when an older save completes and allows a rejected value to retry', async () => {
  let finish!: (result: 'saved' | 'failed') => void;
  const commit = vi.fn(
    () =>
      new Promise<'saved' | 'failed'>((resolve) => {
        finish = resolve;
      }),
  );
  render(<ValueField label="Model" saved="original" onCommit={commit} />);
  const input = screen.getByLabelText('Model') as HTMLInputElement;
  fireEvent.change(input, { target: { value: 'first' } });
  fireEvent.blur(input);
  fireEvent.change(input, { target: { value: 'new draft' } });
  input.focus();
  await act(async () => {
    finish('saved');
    await flush();
  });
  expect(input.value).toBe('new draft');
  expect(document.activeElement).toBe(input);
  fireEvent.blur(input);
  await act(async () => {
    finish('failed');
    await flush();
  });
  expect(input.value).toBe('new draft');
  fireEvent.blur(input);
  expect(commit).toHaveBeenCalledTimes(3);
});
it('submits a reverted field value while its earlier save is pending', async () => {
  const finishes: ((result: 'saved') => void)[] = [];
  const commit = vi.fn(() => new Promise<'saved'>((resolve) => finishes.push(resolve)));
  render(<ValueField label="Model" saved="A" onCommit={commit} />);
  const input = screen.getByLabelText('Model') as HTMLInputElement;
  fireEvent.change(input, { target: { value: 'B' } });
  fireEvent.blur(input);
  fireEvent.change(input, { target: { value: 'A' } });
  fireEvent.blur(input);
  expect(commit).toHaveBeenCalledTimes(2);
  await act(async () => {
    finishes.forEach((finish) => finish('saved'));
    await flush();
  });
});
it('resumes following confirmed values after a staged field is persisted', async () => {
  const commit = vi.fn(async () => 'staged' as const);
  const { rerender } = render(<ValueField label="Model" saved="original" onCommit={commit} />);
  const input = screen.getByLabelText('Model') as HTMLInputElement;
  fireEvent.change(input, { target: { value: 'pending' } });
  fireEvent.blur(input);
  await act(flush);
  rerender(<ValueField label="Model" saved="external" onCommit={commit} />);
  expect(input.value).toBe('pending');
  rerender(<ValueField label="Model" saved="pending" onCommit={commit} />);
  rerender(<ValueField label="Model" saved="later external" onCommit={commit} />);
  expect(input.value).toBe('later external');
});
it('keeps model suggestions optional and publishes persisted values without erasing another field draft', async () => {
  let finish!: (value: unknown) => void;
  const writes: Record<string, unknown>[] = [];
  const { model, props, mount } = setup(
    async (path, options) => {
      if (path.startsWith('/api/models')) throw new Error('catalog offline');
      if (path === '/api/config/plan') return { apply: 'live' };
      if (path === '/api/config') {
        const patch = JSON.parse(String(options?.body)).config;
        writes.push(patch);
        return new Promise((resolve) => {
          finish = resolve;
        });
      }
      return {};
    },
    {
      decision: {
        provider: 'openrouter',
        enabled: true,
        has_api_key: true,
        model: 'old',
        base_url: 'https://old',
      },
    },
  );
  mount(<DecisionPage {...props} />);
  await act(flush);
  const input = screen.getByRole('combobox', { name: 'Decision model' }) as HTMLInputElement;
  const url = screen.getByLabelText('Decision model Base URL') as HTMLInputElement;
  fireEvent.change(input, { target: { value: 'custom/model' } });
  fireEvent.blur(input);
  await act(flush);
  fireEvent.change(url, { target: { value: '' } });
  url.focus();
  await act(async () => {
    finish({
      config: {
        decision: {
          provider: 'openrouter',
          has_api_key: true,
          model: 'custom/model',
          base_url: 'https://old',
        },
      },
      apply: 'live',
    });
    await flush();
  });
  expect(url.value).toBe('');
  expect(document.activeElement).toBe(url);
  expect(writes[0]).toEqual({ decision: { model: 'custom/model' } });
  fireEvent.blur(url);
  await act(flush);
  expect(writes[1]).toEqual({ decision: { base_url: null } });
  model.dispose();
});
it('saves a typed main model id through the combobox field', async () => {
  let config = {
    model: { provider: 'account', model: 'listed' },
    model_providers: { account: { type: 'openai', base_url: 'https://one.example' } },
  };
  const send: Transport = async (path, options) => {
    if (path.startsWith('/api/models')) return { models: [{ id: 'listed', name: 'Listed model' }] };
    if (path === '/api/config/plan') return { apply: 'live' };
    if (path === '/api/config/test') return { ok: true };
    if (options?.method === 'PATCH')
      config = {
        ...config,
        model: { ...config.model, ...JSON.parse(String(options.body)).config.model },
      };
    return { config, config_valid: true, apply: 'live' };
  };
  const app = setup(send, config);
  app.props.route.path = '/model/models';
  app.mount(<ModelPicker {...app.props} />);
  await act(flush);
  const field = screen.getByRole('combobox', { name: 'Model' });
  fireEvent.focus(field);
  fireEvent.change(field, { target: { value: 'custom/saved' } });
  fireEvent.blur(field);
  await act(flush);
  expect(config.model.model).toBe('custom/saved');
  expect(JSON.stringify(app.model.store.get(app.model.modelHistory))).toContain('custom/saved');
  app.model.dispose();
});
it('sets and clears a helper from the main provider without changing the main model', async () => {
  let config: Configuration = {
    model: { provider: 'demo', model: 'main' },
    model_providers: { demo: { type: 'openai' } },
  };
  const writes: unknown[] = [];
  const app = setup(async (path, options) => {
    if (path.startsWith('/api/models')) {
      const record = new URL(path, 'http://board').searchParams.get('record');
      return { models: record === 'demo' ? [{ id: 'fast' }] : [] };
    }
    if (path === '/api/config/plan') return { apply: 'live' };
    if (options?.method === 'PATCH') {
      const patch = JSON.parse(String(options.body)).config;
      writes.push(patch);
      config = { ...config, model: { ...config.model, ...patch.model } };
    }
    return { config, config_valid: true, apply: 'live' };
  }, config);
  app.props.route.path = '/model/main';
  app.mount(<MainModelPage {...app.props} />);
  await act(flush);
  const field = screen.getByRole('combobox', { name: 'Helper model' });
  expect(field.getAttribute('placeholder')).toBe('main');
  fireEvent.focus(field);
  fireEvent.click(screen.getByRole('option', { name: /fast/i }));
  await act(flush);
  fireEvent.change(field, { target: { value: '' } });
  fireEvent.blur(field);
  await act(flush);
  expect(writes).toEqual([{ model: { helper_model: 'fast' } }, { model: { helper_model: null } }]);
  app.model.dispose();
});
it('opens the selected account during a switch and saves a manual ID after catalog authentication fails', async () => {
  const config = {
    model: { provider: 'old', model: 'saved-id', helper_model: 'old-only' },
    model_providers: { old: { type: 'openai' }, next: { type: 'openai' } },
  };
  const writes: unknown[] = [];
  const reads: string[] = [];
  const app = setup(async (path, options) => {
    if (path.startsWith('/api/models')) {
      reads.push(path);
      return {
        source: 'fallback',
        status: 'auth_failed',
        models: [{ id: 'recommended-id', recommended: true }],
      };
    }
    if (path === '/api/config/plan') return { apply: 'live' };
    if (path === '/api/config/test') return { ok: false };
    if (options?.method === 'PATCH') {
      const patch = JSON.parse(String(options.body)).config;
      writes.push(patch);
      return { config: { ...config, model: patch.model }, apply: 'live' };
    }
    return { config };
  }, config);
  app.props.route = { path: '/model/models', query: { provider: 'next' } };
  app.mount(<ModelPicker {...app.props} />);
  await act(flush);
  expect(
    reads.some((path) => new URL(path, 'http://board').searchParams.get('record') === 'next'),
  ).toBe(true);
  const input = screen.getByRole('combobox', { name: 'Model' });
  const notice = screen.getByRole('status');
  expect(input.getAttribute('aria-describedby')).toBe(notice.id);
  expect(notice.textContent).toContain('The provider rejected the API key');
  expect(input.parentElement).toBe(notice.parentElement);
  expect(input.compareDocumentPosition(notice) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  fireEvent.focus(input);
  expect(screen.getByRole('option', { name: /recommended-id/i })).toBeTruthy();
  fireEvent.change(input, { target: { value: 'manual-id' } });
  fireEvent.blur(input);
  await act(flush);
  expect(writes).toEqual([{ model: { provider: 'next', model: 'manual-id', helper_model: null } }]);
  expect(app.props.navigate).toHaveBeenCalledWith('/model/main', { replace: true });
  app.model.dispose();
});
it('excludes rejected custom models from saved choices', async () => {
  const config = {
    model: { provider: 'demo', model: 'original' },
    model_providers: { demo: { type: 'openai' } },
  };
  const send: Transport = async (path) => {
    if (path.startsWith('/api/models')) return { models: [] };
    if (path === '/api/config/plan') throw { status: 400, error: 'rejected' };
    return { config, config_valid: true };
  };
  const app = setup(send, config);
  app.mount(<ModelPicker {...app.props} />);
  await act(flush);
  const field = screen.getByRole('combobox', { name: 'Model' });
  fireEvent.change(field, { target: { value: 'custom/rejected' } });
  fireEvent.blur(field);
  await act(flush);
  expect(JSON.stringify(app.model.store.get(app.model.modelHistory))).not.toContain(
    'custom/rejected',
  );
  app.model.dispose();
});
it.each([
  { spec: { reasoning: { supported: false } }, updatedEffort: null, expected: '' },
  { spec: { reasoning: { supported: true, efforts: ['low'] } }, updatedEffort: 'low' },
  {
    spec: { reasoning: { supported: true, efforts: ['low'] } },
    updatedEffort: 'medium',
    expected: '',
  },
  { spec: undefined, updatedEffort: 'medium' },
])(
  'reconciles reasoning effort with the target model and recent saves (%j)',
  async ({ spec, updatedEffort, expected }) => {
    let config: Configuration = {
      model: { provider: 'demo', model: 'original', reasoning_effort: 'high' },
      model_providers: { demo: { type: 'openai' } },
    };
    let resolveSpec!: (value: unknown) => void;
    const request = new Promise((resolve) => {
      resolveSpec = resolve;
    });
    const app = setup(
      async (path) => (path.startsWith('/api/models?') ? request : { config }),
      config,
    );
    await flush();
    const selection = selectModel(app.props, 'demo', 'openai', 'target');
    if (updatedEffort) {
      config = { ...config, model: { ...config.model, reasoning_effort: updatedEffort } };
      app.model.publishSave({ config });
    }
    resolveSpec({ spec });
    expect(await selection).toEqual({
      model: {
        provider: 'demo',
        model: 'target',
        ...(expected === '' ? { reasoning_effort: '' } : {}),
      },
    });
    app.model.dispose();
  },
);
it('warns after saving a model when the connection probe fails', async () => {
  let config: Configuration = {
    model: {
      provider: 'demo',
      model: 'original',
      reasoning_effort: 'high',
      temperature: 0.2,
    },
    model_providers: { demo: { type: 'openai' } },
  };
  let probe: Record<string, unknown> | undefined;
  const send: Transport = async (path, options) => {
    if (path.startsWith('/api/models')) return { models: [{ id: 'listed', recommended: true }] };
    if (path === '/api/config/plan') return { apply: 'live' };
    if (path === '/api/config/test') {
      probe = JSON.parse(String(options?.body || '{}')).values;
      return { ok: false, results: [{ passed: false, detail: '401' }] };
    }
    if (options?.method === 'PATCH') {
      config = {
        ...config,
        model: { ...config.model, ...JSON.parse(String(options.body)).config.model },
      };
    }
    return { config, config_valid: true, apply: 'live' };
  };
  const app = setup(send, config);
  app.props.route.path = '/model/models';
  app.mount(<ModelPicker {...app.props} />);
  await act(flush);
  const field = screen.getByRole('combobox', { name: 'Model' });
  fireEvent.focus(field);
  fireEvent.click(screen.getByRole('option', { name: /listed/i }));
  await act(flush);
  expect(config.model?.model).toBe('listed');
  await act(flush);
  expect(screen.getByText('Connection failed: 401')).toBeTruthy();
  expect(probe).toMatchObject({
    provider: 'demo',
    model: 'listed',
    reasoning_effort: 'high',
    temperature: 0.2,
  });
  app.model.dispose();
});
it.each(['voice', 'voice-openrouter', 'decision'] as const)(
  'adds confirmed custom %s models to suggestions and keeps them after switching',
  async (kind) => {
    const providerType = kind === 'voice-openrouter' ? 'openrouter' : 'qwen';
    let config: Configuration =
      kind === 'decision'
        ? { decision: { provider: 'openrouter', model: 'custom/first' } }
        : {
            agent: { input_mode: 'realtime' },
            voice_model: { provider: 'demo' },
            voice_model_providers: { demo: { type: providerType, model: 'custom/first' } },
          };
    const reads: string[] = [];
    const app = setup(async (path) => {
      if (path.startsWith('/api/models')) {
        reads.push(path);
        return kind === 'voice-openrouter'
          ? {
              status: 'auth_failed',
              models: [
                { id: 'catalog/live', name: 'Live Model', description: 'Audio', recommended: true },
              ],
            }
          : { models: [] };
      }
      if (path === '/api/config/schema')
        return {
          sections: [
            {
              name: 'voice_model_providers',
              fields: [{ key: 'model', label: 'Voice model', widget: 'text' }],
            },
          ],
        };
      return { config, config_valid: true };
    }, config);
    app.props.route = kind !== 'decision' ? { path: '/voice' } : { path: '/model/decision' };
    app.mount(kind !== 'decision' ? <VoicePage {...app.props} /> : <DecisionPage {...app.props} />);
    await act(flush);
    config =
      kind === 'decision'
        ? { decision: { provider: 'openrouter', model: 'custom/second' } }
        : {
            ...config,
            voice_model_providers: { demo: { type: providerType, model: 'custom/second' } },
          };
    act(() => app.model.publishSave({ config }));
    await act(flush);
    const input = screen.getByRole('combobox');
    fireEvent.focus(input);
    if (kind === 'voice-openrouter') {
      const params = new URL(reads[0] || 'http://board', 'http://board').searchParams;
      expect(params.get('provider')).toBe('openrouter');
      expect(params.get('kind')).toBe('realtime');
      expect(params.get('record')).toBe('demo');
      const notice = screen.getByRole('status');
      expect(input.getAttribute('aria-describedby')).toBe(notice.id);
      expect(screen.getByRole('option', { name: /Live Model.*Audio/ })).toBeTruthy();
    } else {
      if (kind === 'voice') expect(reads).toEqual([]);
      fireEvent.change(input, { target: { value: '' } });
    }
    expect(screen.getByRole('option', { name: 'custom/first' })).toBeTruthy();
    expect(screen.getByRole('option', { name: 'custom/second' })).toBeTruthy();
    app.model.dispose();
  },
);
it.each(['click', 'keyboard'] as const)(
  'selects an inline decision model by %s while keeping custom input and focus',
  async (method) => {
    let config = { decision: { provider: 'openrouter', model: 'old' } };
    const writes: unknown[] = [];
    const { model, props, mount } = setup(async (path, options) => {
      if (path.startsWith('/api/models'))
        return {
          models: [
            { id: '~typesafe/jev-latest', name: 'Jev Latest' },
            { id: '~typesafe/jev-1.14', name: 'Jev 1.14' },
          ],
        };
      if (path === '/api/config/plan') return { apply: 'live' };
      if (path === '/api/config' && options?.method === 'PATCH') {
        const patch = JSON.parse(String(options.body)).config;
        writes.push(patch);
        config = { decision: { ...config.decision, ...patch.decision } };
      }
      return { config, config_valid: true, apply: 'live' };
    }, config);
    mount(<DecisionPage {...props} />);
    const user = userEvent.setup();
    await act(flush);
    const input = screen.getByRole('combobox', { name: 'Decision model' }) as HTMLInputElement;
    await user.click(input);
    await user.clear(input);
    await user.type(input, 'Jev');
    const list = screen.getByRole('listbox', { name: 'Decision model' });
    expect(list.classList.contains('ds-suggestions')).toBe(true);
    expect(screen.getByRole('option', { name: 'Jev Latest ~typesafe/jev-latest' })).toBeTruthy();
    fireEvent.keyDown(input, { key: 'ArrowDown', isComposing: true });
    fireEvent.keyDown(input, { key: 'Enter', isComposing: true });
    expect(writes).toEqual([]);
    expect(input.getAttribute('aria-activedescendant')).toBe(null);
    if (method === 'click') {
      await user.click(screen.getByRole('option', { name: 'Jev 1.14 ~typesafe/jev-1.14' }));
    } else {
      await user.keyboard('{ArrowDown}{ArrowDown}{Enter}');
    }
    await act(flush);
    expect(writes).toEqual([{ decision: { model: '~typesafe/jev-1.14' } }]);
    expect(input.value).toBe('~typesafe/jev-1.14');
    expect(document.activeElement).toBe(input);
    expect(screen.queryByRole('listbox')).toBe(null);
    await user.clear(input);
    await user.type(input, 'Jev');
    await user.keyboard('{ArrowUp}');
    expect(screen.getByRole('option', { selected: true }).textContent).toContain('Jev 1.14');
    await user.keyboard('{Escape}');
    expect(screen.queryByRole('listbox')).toBe(null);
    expect(document.activeElement).toBe(input);
    await user.clear(input);
    await user.type(input, 'custom/model{Enter}');
    await act(flush);
    expect(writes).toEqual([
      { decision: { model: '~typesafe/jev-1.14' } },
      { decision: { model: 'custom/model' } },
    ]);
    model.dispose();
  },
);
it('saves a subscription record only after approval and opens the picker after token exchange', async () => {
  vi.useFakeTimers();
  const writes: unknown[] = [];
  let starts = 0;
  let polls = 0;
  let finishLogin!: (value: { connected: boolean }) => void;
  const pending = new Promise((resolve) => {
    finishLogin = resolve;
  });
  const finish = vi.fn(() => pending);
  const { model, props, mount } = setup(async (path, options) => {
    if (path === '/api/config/schema') return { sections: [] };
    if (path === '/api/config/plan') return { apply: 'live' };
    if (path === '/api/config' && options?.method === 'PATCH') {
      const config = JSON.parse(String(options.body)).config;
      writes.push(config);
      return { config };
    }
    if (path === '/api/models/openai-codex/login') {
      const { action, session } = JSON.parse(String(options?.body));
      if (action === 'start') {
        if (++starts === 1)
          throw Object.assign(new Error('HTTP 502'), {
            code: 'unsupported_country_region_territory',
          });
        return { session: 'test', user_code: 'ABC-123', interval: 5 };
      }
      if (action === 'status') return { connected: false };
      expect(session).toBe('test');
      if (action === 'poll') return { ready: ++polls === 2 };
      expect(action).toBe('finish');
      expect(writes).toEqual([{ model_providers: { 'openai-codex': { type: 'openai-codex' } } }]);
      return finish();
    }
    return {};
  });
  try {
    mount(
      <ProviderForm
        props={props}
        recordSection="model_providers"
        type="openai-codex"
        back="/model/providers"
      />,
    );
    await act(flush);
    expect(screen.queryByLabelText('API Key')).toBeNull();
    expect(screen.queryByLabelText('Base URL')).toBeNull();
    fireEvent.click(screen.getByText('Sign in with ChatGPT'));
    await act(flush);
    expect(screen.getByRole('alert').textContent).toMatch(/country or region/);
    expect(writes).toEqual([]);
    fireEvent.click(screen.getByText('Sign in with ChatGPT'));
    await act(flush);
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.getByText('ABC-123')).toBeTruthy();
    await act(async () => vi.advanceTimersByTimeAsync(5000));
    expect(writes).toEqual([]);
    expect(props.navigate).not.toHaveBeenCalled();
    await act(async () => vi.advanceTimersByTimeAsync(5000));
    expect(finish).toHaveBeenCalledTimes(1);
    expect(props.navigate).not.toHaveBeenCalled();
    finishLogin({ connected: true });
    await act(flush);
    expect(props.navigate).toHaveBeenCalledWith('/model/models?provider=openai-codex', {
      replace: true,
    });
  } finally {
    model.dispose();
    vi.useRealTimers();
  }
});
it('omits blank stored secrets and follows schema visibility in provider forms', async () => {
  const writes: unknown[] = [];
  const { model, props, mount } = setup(
    async (path, options) => {
      if (path === '/api/config/schema')
        return {
          sections: [
            {
              name: 'model_providers',
              fields: [
                { key: 'api_key', secret: true },
                { key: 'base_url' },
                {
                  key: 'secret_key',
                  secret: true,
                  visibleWhen: {
                    all: [{ field: 'model_providers.type', op: 'eq', value: 'other' }],
                  },
                },
              ],
            },
          ],
        };
      if (path === '/api/config/plan') return { apply: 'live' };
      if (path === '/api/config') {
        writes.push(JSON.parse(String(options?.body)).config);
        return {
          config: {
            model_providers: {
              existing: { type: 'openai', has_api_key: true, base_url: 'https://new' },
            },
          },
          apply: 'live',
        };
      }
      return {};
    },
    {
      model_providers: { existing: { type: 'openai', has_api_key: true, base_url: 'https://old' } },
    },
  );
  mount(
    <ProviderForm
      props={props}
      recordSection="model_providers"
      type="openai"
      existingName="existing"
      back="/model/providers"
    />,
  );
  await act(flush);
  expect(screen.queryByLabelText('secret_key')).toBe(null);
  const input = screen.getByLabelText('Base URL');
  fireEvent.change(input, { target: { value: 'https://new' } });
  fireEvent.submit(input.closest('form')!);
  await act(flush);
  expect(writes).toEqual([
    { model_providers: { existing: { type: 'openai', base_url: 'https://new' } } },
  ]);
  model.dispose();
});
it.each([
  { saved: false, provider: 'openrouter', label: 'Not set' },
  { saved: true, provider: 'openai', label: 'OpenAI' },
])('opens the provider list for the main model (saved=$saved)', async (test) => {
  const savedModel = { provider: test.provider, has_saved_provider: test.saved, model: 'example' };
  const connectionTests = vi.fn();
  const { model, props, mount } = setup(
    async (path, options) => {
      if (path === '/api/config/test') {
        connectionTests(JSON.parse(String(options?.body)));
        return { ok: true };
      }
      return { models: [] };
    },
    { model: savedModel },
  );
  mount(<MainModelPage {...props} />);
  await act(flush);
  fireEvent.click(screen.getByRole('button', { name: new RegExp(test.label) }));
  expect(props.navigate).toHaveBeenCalledWith('/model/providers');
  const connectionTest = screen.queryByRole('button', { name: 'Test connection' });
  if (test.saved) {
    expect(connectionTest).not.toBeNull();
    fireEvent.click(connectionTest!);
    await act(flush);
    expect(connectionTests).toHaveBeenCalledWith({ section: 'model', values: savedModel });
  } else {
    expect(connectionTest).toBeNull();
  }
  model.dispose();
});
it.each(['openai', 'ollama'])(
  'retries the same persisted %s provider after a reload failure',
  async (type) => {
    const writes: unknown[] = [];
    const withKey = type === 'openai';
    const field = withKey ? { key: 'api_key', secret: true } : { key: 'base_url' };
    const config = { model_providers: { [type]: { type, has_api_key: withKey } } };
    const { model, props, mount } = setup(async (path, options) => {
      if (path === '/api/config/schema')
        return { sections: [{ name: 'model_providers', fields: [field] }] };
      if (path === '/api/config/plan') return { apply: 'live' };
      if (path === '/api/config' && options?.method === 'PATCH') {
        writes.push(JSON.parse(String(options.body)).config);
        if (writes.length === 1)
          throw Object.assign(new Error('Agent reload failed'), { persisted: true, config });
      }
      return { config: writes.length ? config : {} };
    });
    mount(
      <ProviderForm
        props={props}
        recordSection="model_providers"
        type={type}
        back="/model/providers"
        afterSavePath={(name) => `/model/models?provider=${name}`}
      />,
    );
    await act(flush);
    // Retry both edited credentials and untouched provider defaults through the Save action.
    const keys = ['first-key', 'updated-key'];
    for (const key of keys) {
      expect(props.navigate).not.toHaveBeenCalled();
      if (withKey) fireEvent.change(screen.getByLabelText('API Key'), { target: { value: key } });
      fireEvent(window, new Event('aico:save-request'));
      await act(flush);
    }
    expect(writes).toEqual(
      keys.map((key) => ({
        model_providers: { [type]: withKey ? { type, api_key: key } : { type } },
      })),
    );
    expect(props.navigate).toHaveBeenCalledWith(`/model/models?provider=${type}`, {
      replace: true,
    });
    model.dispose();
  },
);
it('locks provider and schema choices while a provider save is pending', async () => {
  let rejectSave!: (error: Error) => void;
  let notifySave!: () => void;
  const saveStarted = new Promise<void>((resolve) => {
    notifySave = resolve;
  });
  const { model, props, mount } = setup(
    async (path, options) => {
      if (path === '/api/config/schema')
        return {
          sections: [
            {
              name: 'model_providers',
              fields: [
                {
                  key: 'region',
                  widget: 'select',
                  enum: [
                    { value: 'one', label: 'One' },
                    { value: 'two', label: 'Two' },
                  ],
                },
                { key: 'base_url' },
              ],
            },
          ],
        };
      if (path === '/api/config/plan') return { apply: 'live' };
      if (path === '/api/config' && options?.method === 'PATCH') {
        notifySave();
        return new Promise((_resolve, reject) => {
          rejectSave = reject;
        });
      }
      return { config: {} };
    },
    {
      model_providers: {
        existing: { type: 'custom', region: 'one', base_url: 'https://old' },
      },
    },
  );
  const view = mount(
    <ProviderForm
      props={props}
      recordSection="model_providers"
      type="custom"
      existingName="existing"
      back="/model/providers"
    />,
  );
  await act(flush);
  fireEvent.change(screen.getByLabelText('Base URL'), { target: { value: 'https://new' } });
  fireEvent.submit(view.container.querySelector('form')!);
  await act(async () => {
    await saveStarted;
    await flush();
  });

  const choiceRows = () => [
    ...view.container.querySelectorAll<HTMLElement>('.ds-form-card .ds-row--outlined'),
  ];
  expect(choiceRows()).toHaveLength(2);
  choiceRows().forEach((row) => fireEvent.click(row));
  expect(screen.queryByRole('dialog')).toBe(null);

  await act(async () => {
    rejectSave(new Error('write failed'));
    await flush();
  });
  fireEvent.click(choiceRows()[0]);
  expect(screen.getByRole('dialog')).toBeTruthy();
  model.dispose();
});
it('computes the current restart plan before committing and guards native saves against duplicates', async () => {
  const send = vi.fn(async (path: string, _options?: RequestInit) =>
    path === '/api/config/plan'
      ? { apply: 'agent_restart' }
      : { apply: 'live', config: { agent: { input_mode: 'stt' } } },
  );
  const { model, props, mount } = setup(send);
  function Form() {
    const saver = useSettings(props, 'Settings');
    return (
      <button
        onClick={async () => {
          await saver.change('mode', { agent: { input_mode: 'stt' } });
          await saver.commit();
        }}
      >
        Change
      </button>
    );
  }
  mount(<Form />);
  fireEvent.click(screen.getByText('Change'));
  await act(flush);
  expect(screen.getByRole('dialog')).toBeTruthy();
  const writes = () =>
    send.mock.calls.filter(
      ([path, options]) => path === '/api/config' && options?.method === 'PATCH',
    );
  expect(writes()).toHaveLength(0);
  window.dispatchEvent(new Event('aico:save-request'));
  fireEvent.click(screen.getByText('Save & Restart'));
  await act(flush);
  expect(writes()).toHaveLength(1);
  model.dispose();
});
it('saves only the staged entries whose restart level was confirmed', async () => {
  let releasePlan!: (value: { apply: string }) => void;
  const send = vi.fn(async (path: string, options?: RequestInit) => {
    if (path === '/api/config/plan') {
      const patch = JSON.parse(String(options?.body)).config;
      if (patch.hid) return new Promise<{ apply: string }>((resolve) => (releasePlan = resolve));
      return { apply: 'agent_restart' };
    }
    return { apply: 'live', config: {} };
  });
  const { model, props, mount } = setup(send);
  function Form() {
    const saver = useSettings(props, 'Settings');
    return (
      <>
        <button onClick={() => void saver.change('agent', { agent: { input_mode: 'stt' } })}>
          Stage agent
        </button>
        <button onClick={() => void saver.change('hid', { hid: { keyboard_layout: 'azerty' } })}>
          Stage reboot
        </button>
        <button onClick={() => void saver.commit()}>Commit</button>
      </>
    );
  }
  mount(<Form />);
  fireEvent.click(screen.getByText('Stage agent'));
  await act(flush);
  fireEvent.click(screen.getByText('Stage reboot'));
  fireEvent.click(screen.getByText('Commit'));
  await act(flush);
  expect(screen.getByRole('dialog')).toBeTruthy();
  await act(async () => {
    releasePlan({ apply: 'reboot' });
    await flush();
  });
  fireEvent.click(screen.getByText('Save & Restart'));
  await act(flush);
  const writes = send.mock.calls
    .filter(([path, options]) => path === '/api/config' && options?.method === 'PATCH')
    .map(([, options]) => JSON.parse(String(options?.body)).config);
  expect(writes).toEqual([{ agent: { input_mode: 'stt' } }]);
  fireEvent.click(screen.getByText('Commit'));
  await act(flush);
  expect(screen.getByRole('dialog')).toBeTruthy();
  expect(screen.getByText(/reboot/i)).toBeTruthy();
  model.dispose();
});
it('replaces a staged field after a duplicate submission and a revert during another commit', async () => {
  let releasePlan!: (value: { apply: string }) => void;
  const send = vi.fn(async (path: string, options?: RequestInit) => {
    const patch = JSON.parse(String(options?.body)).config;
    if (path === '/api/config/plan') {
      if (patch.model?.model === 'B')
        return new Promise<{ apply: string }>((resolve) => (releasePlan = resolve));
      return { apply: patch.agent ? 'agent_restart' : 'live' };
    }
    return { apply: 'live', config: { model: { model: 'A' }, ...patch } };
  });
  const { model, props, mount } = setup(send, { model: { model: 'A' } });
  function Form() {
    const saver = useSettings(props, 'Settings');
    return (
      <>
        <ValueField
          label="Model"
          saved={saver.config.model?.model}
          onCommit={(value) => saver.change('model', { model: { model: String(value) } })}
        />
        <button onClick={() => void saver.change('agent', { agent: { input_mode: 'stt' } })}>
          Stage agent
        </button>
        <button onClick={() => void saver.commit()}>Commit</button>
      </>
    );
  }
  mount(<Form />);
  fireEvent.click(screen.getByText('Stage agent'));
  await act(flush);
  const input = screen.getByLabelText('Model') as HTMLInputElement;
  fireEvent.change(input, { target: { value: 'B' } });
  fireEvent.blur(input);
  fireEvent.change(input, { target: { value: 'C' } });
  fireEvent.change(input, { target: { value: 'B' } });
  fireEvent.blur(input);
  expect(send.mock.calls.filter(([path]) => path === '/api/config/plan')).toHaveLength(2);
  fireEvent.click(screen.getByText('Commit'));
  await act(flush);
  await act(async () => {
    releasePlan({ apply: 'live' });
    await flush();
  });
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  await act(flush);
  fireEvent.change(input, { target: { value: 'A' } });
  fireEvent.blur(input);
  await act(flush);
  expect(input.value).toBe('A');
  fireEvent.click(screen.getByText('Commit'));
  await act(flush);
  fireEvent.click(screen.getByRole('button', { name: 'Save & Restart' }));
  await act(flush);
  const writes = send.mock.calls
    .filter(([path, options]) => path === '/api/config' && options?.method === 'PATCH')
    .map(([, options]) => JSON.parse(String(options?.body)).config);
  expect(writes).toEqual([{ model: { model: 'A' } }, { agent: { input_mode: 'stt' } }]);
  model.dispose();
});
it('keeps raw TOML recovery writable only after a successful read and preserves failed edits', async () => {
  let offline = true;
  vi.stubGlobal('fetch', async () => {
    if (offline) throw new Error('TOML offline');
    return new Response('[agent]\nlocale="en-US"');
  });
  const send = vi.fn(async () => {
    throw new Error('invalid TOML');
  });
  const { model, props, mount } = setup(send);
  props.route.path = '/advanced/config';
  mount(<RawConfigPage {...props} />);
  await act(flush);
  const input = screen.getByLabelText('Edit Configuration') as HTMLTextAreaElement;
  expect(input.disabled).toBe(true);
  offline = false;
  fireEvent.click(screen.getByText('Retry'));
  await act(flush);
  expect(input.disabled).toBe(false);
  fireEvent.change(input, { target: { value: 'draft = invalid' } });
  fireEvent(window, new Event('aico:save-request'));
  await act(flush);
  expect(send).toHaveBeenCalledWith(
    '/api/config/backup',
    expect.objectContaining({
      method: 'PUT',
      body: 'draft = invalid',
    }),
  );
  expect(input.value).toBe('draft = invalid');
  model.dispose();
});
it.each(['continue', 'cancel', 'same device', 'identity only', 'OTA pending'])(
  'handles the restore identity check for %s',
  async (scenario) => {
    const components =
      scenario === 'identity only'
        ? ['device_identity']
        : ['agent_config', 'device_identity', 'agent_memory'];
    const plans: unknown[] = [];
    const steps: string[] = [];
    const job = '/api/restore/jobs/test';
    vi.stubGlobal('fetch', async (path: string, options?: RequestInit) => {
      if (path === '/api/maintenance/sessions') return maintenanceSession();
      if (path === '/api/backup/capabilities' || path === '/api/maintenance/current')
        return Response.json({});
      if (path === '/api/restore/jobs')
        return Response.json({ job_id: 'test', state: 'restore_ingest', chunk_size: 100 });
      steps.push(options?.method === 'DELETE' ? 'cancel' : path.slice(job.length));
      if (path === job + '/chunks/0')
        return Response.json({
          job_id: 'test',
          state: 'awaiting_plan',
          manifest: { components: components.map((id) => ({ id })) },
        });
      if (path === job + '/plan') {
        plans.push(JSON.parse(String(options?.body)));
        if (scenario === 'OTA pending')
          return Response.json({ error: 'ota_pending_boot' }, { status: 409 });
        if (plans.length === 1 && scenario !== 'same device')
          return Response.json({ error: 'source_device_mismatch' }, { status: 409 });
        return Response.json({ state: 'uploading_and_staging' });
      }
      if (path === job + '/chunks/1') return Response.json({ state: 'validating' });
      if (path === job + '/validate')
        return Response.json({ state: 'prepared', plan_digest: 'digest' });
      if (path === job + '/apply') return Response.json({ state: 'completed' });
      if (path === job && options?.method === 'DELETE')
        return Response.json({ state: 'cancelled' });
      throw new Error(`Unexpected request: ${path}`);
    });
    const { model, mount } = setup(vi.fn());
    const { container } = mount(<BackupPanel model={model} />);
    await act(flush);
    fireEvent.change(container.querySelector('input[accept*=".aico-backup"]')!, {
      target: { files: [makeRestoreArchive()] },
    });
    const first = await screen.findByRole('dialog', { name: 'Restore this backup?' });
    fireEvent.click(within(first).getByText('Restore Backup'));
    if (scenario === 'continue' || scenario === 'cancel') {
      const prompt = await screen.findByRole('dialog', {
        name: 'Restore without the device identity?',
      });
      expect(prompt.textContent).toContain('SSH host keys');
      expect(steps).toEqual(['/chunks/0', '/plan']);
      fireEvent.click(
        within(prompt).getByText(scenario === 'continue' ? 'Skip identity and restore' : 'Cancel'),
      );
    }
    const success = scenario === 'continue' || scenario === 'same device';
    await screen.findByText(
      success
        ? /Restore completed/
        : scenario === 'cancel'
          ? /Operation cancelled/
          : /Restore failed/,
    );
    expect(plans[0]).toMatchObject({ components, confirm_identity: false });
    expect(plans).toHaveLength(scenario === 'continue' ? 2 : 1);
    if (scenario === 'continue')
      expect(plans[1]).toEqual({
        components: ['agent_config', 'agent_memory'],
        sd_strategy: 'allow_different',
        confirm_conflicts: true,
        confirm_identity: false,
      });
    expect(steps).toEqual([
      '/chunks/0',
      '/plan',
      ...(scenario === 'continue' ? ['/plan'] : []),
      ...(success ? ['/chunks/1', '/validate', '/apply'] : ['cancel']),
    ]);
    model.dispose();
  },
);

it('traps dialog focus and restores its opener on close', () => {
  const view = render(
    <>
      <button>Open</button>
    </>,
  );
  const opener = screen.getByText('Open');
  opener.focus();
  view.rerender(
    <>
      <button>Open</button>
      <Modal title="Join" onClose={() => view.rerender(<button>Open</button>)}>
        <input aria-label="Password" />
        <button>Join</button>
      </Modal>
    </>,
  );
  const input = screen.getByLabelText('Password');
  expect(document.activeElement).toBe(input);
  const close = document.querySelector<HTMLElement>('[data-action="close-sheet"]')!;
  close.focus();
  fireEvent.keyDown(close, { key: 'Tab', shiftKey: true });
  expect(document.activeElement).toBe(screen.getByText('Join', { selector: 'button' }));
  fireEvent.keyDown(input, { key: 'Escape' });
  expect(screen.queryByRole('dialog')).toBe(null);
  expect(document.activeElement).toBe(opener);
});
function sheetPointer(
  target: Element,
  type: string,
  y: number,
  x = 10,
  id = 1,
  pointerType = 'mouse',
  buttons = type === 'pointerup' || type === 'pointercancel' ? 0 : 1,
) {
  fireEvent(
    target,
    Object.assign(
      new MouseEvent(type, { bubbles: true, button: 0, buttons, clientX: x, clientY: y }),
      { pointerId: id, pointerType, isPrimary: true },
    ),
  );
}
it.each(['.ds-sheet__grabber', '.ds-sheet__title', '.ds-sheet__body'])(
  'follows drags from %s, snaps back below the threshold, and dismisses above it',
  (origin) => {
    vi.useFakeTimers();
    try {
      const close = vi.fn();
      render(
        <Modal title="Sheet" onClose={close}>
          <input aria-label="Draft" />
        </Modal>,
      );
      const dialog = screen.getByRole('dialog');
      const panel = dialog.querySelector<HTMLElement>('.ds-sheet__panel')!;
      Object.defineProperty(panel, 'offsetHeight', { value: 400 });
      const start = dialog.querySelector(origin)!;
      sheetPointer(start, 'pointerdown', 10);
      sheetPointer(panel, 'pointermove', 120);
      expect(panel.style.transform).toBe('translateY(110px)');
      expect(panel.style.transition).toBe('none');
      sheetPointer(panel, 'pointerup', 120);
      expect(panel.style.transform).toBe('');
      expect(panel.style.transition).toBe('');
      expect(close).not.toHaveBeenCalled();
      sheetPointer(start, 'pointerdown', 10);
      sheetPointer(panel, 'pointermove', 140);
      sheetPointer(panel, 'pointerup', 140);
      expect(panel.style.transform).toBe('translateY(100%)');
      expect(close).not.toHaveBeenCalled();
      if (origin === '.ds-sheet__title') {
        fireEvent(
          panel,
          Object.assign(new Event('transitionend', { bubbles: true }), {
            propertyName: 'transform',
          }),
        );
        expect(close).toHaveBeenCalledTimes(1);
      }
      act(() => vi.advanceTimersByTime(400));
      expect(close).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  },
);
it('keeps form controls and scrolled content usable without starting a dismiss gesture', () => {
  const close = vi.fn();
  render(
    <Modal title="Sheet" onClose={close}>
      <label>
        Draft <input />
      </label>
      <button>Save</button>
    </Modal>,
  );
  const dialog = screen.getByRole('dialog');
  const panel = dialog.querySelector<HTMLElement>('.ds-sheet__panel')!;
  const controls = [
    screen.getByLabelText('Draft'),
    screen.getByText('Draft'),
    screen.getByText('Save'),
  ];
  for (const control of controls) {
    sheetPointer(control, 'pointerdown', 10);
    sheetPointer(panel, 'pointermove', 210);
    sheetPointer(panel, 'pointerup', 210);
    expect(panel.style.transform).toBe('');
  }
  panel.scrollTop = 50;
  sheetPointer(dialog.querySelector('.ds-sheet__body')!, 'pointerdown', 10);
  sheetPointer(panel, 'pointermove', 210);
  sheetPointer(panel, 'pointerup', 210);
  expect(panel.style.transform).toBe('');
  // The handle remains usable even after scrolling a long form.
  sheetPointer(dialog.querySelector('.ds-sheet__grabber')!, 'pointerdown', 10);
  sheetPointer(panel, 'pointermove', 40);
  expect(panel.style.transform).toBe('translateY(30px)');
  sheetPointer(panel, 'pointercancel', 40);
  expect(panel.style.transform).toBe('');
  expect(close).not.toHaveBeenCalled();
});
it.each(['pointercancel', 'lostpointercapture'])(
  'snaps back on %s and ignores other pointers and horizontal gestures',
  (cancel) => {
    const close = vi.fn();
    render(
      <Modal title="Sheet" onClose={close}>
        Content
      </Modal>,
    );
    const dialog = screen.getByRole('dialog');
    const panel = dialog.querySelector<HTMLElement>('.ds-sheet__panel')!;
    const handle = dialog.querySelector('.ds-sheet__grabber')!;
    sheetPointer(handle, 'pointerdown', 10);
    sheetPointer(panel, 'pointermove', 210, 10, 2);
    expect(panel.style.transform).toBe('');
    sheetPointer(panel, 'pointermove', 210);
    expect(panel.style.transform).toBe('translateY(200px)');
    sheetPointer(panel, cancel, 210);
    sheetPointer(panel, 'pointerup', 210);
    expect(panel.style.transform).toBe('');
    sheetPointer(handle, 'pointerdown', 10);
    sheetPointer(panel, 'pointermove', 12, 60);
    sheetPointer(panel, 'pointermove', 210, 60);
    sheetPointer(panel, 'pointerup', 210, 60);
    expect(panel.style.transform).toBe('');
    expect(close).not.toHaveBeenCalled();
  },
);
it('resets a mouse gesture when its button was released outside the panel', () => {
  const close = vi.fn();
  render(
    <Modal title="Sheet" onClose={close}>
      Content
    </Modal>,
  );
  const dialog = screen.getByRole('dialog');
  const panel = dialog.querySelector<HTMLElement>('.ds-sheet__panel')!;
  const handle = dialog.querySelector('.ds-sheet__grabber')!;
  sheetPointer(handle, 'pointerdown', 10);
  // The pointerup bubbles through the dialog but never reaches the panel handler.
  sheetPointer(dialog, 'pointerup', 10);
  sheetPointer(panel, 'pointermove', 120, 10, 1, 'mouse', 0);
  expect(panel.style.transform).toBe('');
  sheetPointer(panel, 'pointermove', 140);
  expect(panel.style.transform).toBe('');
  sheetPointer(handle, 'pointerdown', 10);
  sheetPointer(panel, 'pointermove', 130);
  expect(panel.style.transform).toBe('translateY(120px)');
  sheetPointer(panel, 'pointercancel', 130);
  expect(panel.style.transform).toBe('');
  expect(close).not.toHaveBeenCalled();
});
it('ignores descendant capture loss while transferring pointer capture to the panel', () => {
  const close = vi.fn();
  render(
    <Modal title="Sheet" onClose={close}>
      Content
    </Modal>,
  );
  const dialog = screen.getByRole('dialog');
  const panel = dialog.querySelector<HTMLElement>('.ds-sheet__panel')!;
  const handle = dialog.querySelector('.ds-sheet__grabber')!;
  Object.defineProperty(panel, 'setPointerCapture', { value: vi.fn() });
  Object.defineProperty(panel, 'offsetHeight', { value: 400 });
  sheetPointer(handle, 'pointerdown', 10, 10, 2, 'touch');
  sheetPointer(handle, 'pointermove', 210, 10, 2, 'touch');
  expect(panel.setPointerCapture).toHaveBeenCalledWith(2);
  expect(panel.style.transform).toBe('translateY(200px)');
  // Native capture transfer dispatches lostpointercapture on the former target.
  sheetPointer(handle, 'lostpointercapture', 210, 10, 2, 'touch');
  expect(panel.style.transform).toBe('translateY(200px)');
  sheetPointer(panel, 'pointerup', 210, 10, 2, 'touch');
  expect(panel.style.transform).toBe('translateY(100%)');
  expect(close).not.toHaveBeenCalled();
});
it('still cancels a drag when pointercancel bubbles from a descendant', () => {
  const close = vi.fn();
  render(
    <Modal title="Sheet" onClose={close}>
      Content
    </Modal>,
  );
  const dialog = screen.getByRole('dialog');
  const panel = dialog.querySelector<HTMLElement>('.ds-sheet__panel')!;
  const handle = dialog.querySelector('.ds-sheet__grabber')!;
  sheetPointer(handle, 'pointerdown', 10, 10, 3, 'touch');
  sheetPointer(handle, 'pointermove', 210, 10, 3, 'touch');
  sheetPointer(handle, 'pointercancel', 210, 10, 3, 'touch');
  expect(panel.style.transform).toBe('');
  expect(close).not.toHaveBeenCalled();
});
it('blocks dismissal while busy, including when a write starts during a closing animation', () => {
  vi.useFakeTimers();
  try {
    const close = vi.fn();
    const content = (busy: boolean) => (
      <Modal title="Sheet" onClose={close} busy={busy}>
        Content
      </Modal>
    );
    const view = render(content(false));
    const dialog = screen.getByRole('dialog');
    const panel = dialog.querySelector<HTMLElement>('.ds-sheet__panel')!;
    const handle = dialog.querySelector('.ds-sheet__grabber')!;
    sheetPointer(handle, 'pointerdown', 10);
    sheetPointer(panel, 'pointermove', 210);
    sheetPointer(panel, 'pointerup', 210);
    view.rerender(content(true));
    act(() => vi.advanceTimersByTime(400));
    expect(panel.style.transform).toBe('');
    sheetPointer(handle, 'pointerdown', 10);
    sheetPointer(panel, 'pointermove', 210);
    sheetPointer(panel, 'pointerup', 210);
    fireEvent.keyDown(dialog, { key: 'Escape' });
    fireEvent.click(dialog.querySelector('.ds-sheet__scrim')!);
    act(() => vi.advanceTimersByTime(400));
    expect(close).not.toHaveBeenCalled();
    view.rerender(content(false));
    sheetPointer(handle, 'pointerdown', 10);
    sheetPointer(panel, 'pointermove', 210);
    sheetPointer(panel, 'pointerup', 210);
    act(() => vi.advanceTimersByTime(400));
    expect(close).toHaveBeenCalledTimes(1);
  } finally {
    vi.useRealTimers();
  }
});
it.each(['cancel', 'escape', 'scrim', 'confirm'])(
  'keeps confirmation focus contained and settles through %s',
  async (action) => {
    render(
      <>
        <button>Open confirmation</button>
        <OverlayHost />
      </>,
    );
    const opener = screen.getByRole('button', { name: 'Open confirmation' });
    opener.focus();
    let result!: Promise<boolean>;
    act(() => {
      result = confirmSheet({
        title: 'Update?',
        body: 'Services may restart.',
        confirmLabel: 'Update',
      });
    });
    const dialog = screen.getByRole('dialog', { name: 'Update?' });
    expect(document.getElementById(dialog.getAttribute('aria-describedby')!)?.textContent).toBe(
      'Services may restart.',
    );
    const cancel = screen.getByRole('button', { name: 'Cancel' });
    const confirm = screen.getByRole('button', { name: 'Update' });
    expect(document.activeElement).toBe(cancel);
    fireEvent.keyDown(cancel, { key: 'Tab' });
    expect(document.activeElement).toBe(confirm);
    fireEvent.keyDown(confirm, { key: 'Tab', shiftKey: true });
    expect(document.activeElement).toBe(cancel);
    if (action === 'escape') fireEvent.keyDown(cancel, { key: 'Escape' });
    else if (action === 'scrim') fireEvent.click(dialog.querySelector('.ds-action-sheet__scrim')!);
    else fireEvent.click(action === 'confirm' ? confirm : cancel);
    await expect(result).resolves.toBe(action === 'confirm');
    expect(screen.queryByRole('dialog')).toBe(null);
    expect(document.activeElement).toBe(opener);
  },
);
it('keeps restart progress modal until completion or a dismissible failure', () => {
  render(
    <>
      <button>Restart</button>
      <OverlayHost />
    </>,
  );
  const opener = screen.getByRole('button', { name: 'Restart' });
  opener.focus();
  let progress!: ReturnType<typeof showProgress>;
  act(() => {
    progress = showProgress('Restarting', 'Waiting for the device.');
  });
  fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' });
  expect(screen.getByRole('dialog', { name: 'Restarting' })).toBeTruthy();
  act(() => progress.fail('Device unavailable.'));
  expect(screen.getByRole('status').textContent).toBe('Device unavailable.');
  fireEvent.click(screen.getByRole('button', { name: 'Close' }));
  expect(screen.queryByRole('dialog')).toBe(null);
  expect(document.activeElement).toBe(opener);
  act(() => {
    progress = showProgress('Restarting', 'Waiting for the device.');
  });
  act(() => progress.remove());
  expect(screen.queryByRole('dialog')).toBe(null);
});
it('restores app interactivity only after the last overlapping modal closes', () => {
  const app = document.createElement('div');
  app.id = 'app';
  document.body.append(app);
  let firstOpen = true;
  let secondOpen = false;
  const content = () => (
    <>
      {firstOpen && (
        <Modal title="Progress" onClose={() => {}}>
          <button>Progress action</button>
        </Modal>
      )}
      {secondOpen && (
        <Modal title="Confirm" onClose={() => {}}>
          <button>Confirm action</button>
        </Modal>
      )}
    </>
  );
  const view = render(content(), { container: app });
  expect(app.inert).toBe(true);
  secondOpen = true;
  view.rerender(content());
  firstOpen = false;
  view.rerender(content());
  expect(app.inert).toBe(true);
  secondOpen = false;
  view.rerender(content());
  expect(app.inert).toBe(false);
  app.remove();
});
it('does not save settings when apply planning is unavailable', async () => {
  const send = vi.fn(async (path: string, _options?: RequestInit) => {
    if (path === '/api/config/plan')
      throw Object.assign(new Error('plan unavailable'), { status: 503 });
    return { apply: 'reboot', config: {} };
  });
  const { model, props, mount } = setup(send);
  function Form() {
    const saver = useSettings(props, 'Settings');
    const [result, setResult] = useState('');
    return (
      <>
        <button
          onClick={async () => setResult(await saver.change('wifi', { wifi: { enabled: true } }))}
        >
          Save setting
        </button>
        <output>{result}</output>
      </>
    );
  }
  mount(<Form />);
  fireEvent.click(screen.getByText('Save setting'));
  await act(flush);
  expect(screen.getByText('failed')).toBeTruthy();
  expect(
    send.mock.calls.some(
      ([path, options]) => path === '/api/config' && options?.method === 'PATCH',
    ),
  ).toBe(false);
  model.dispose();
});

it('labels a known provider and keeps a dangling provider name readable', () => {
  expect(recordLabel('openrouter', { type: 'openrouter' })).toBe('OpenRouter');
  expect(recordLabel('openrouter', undefined)).toBe('openrouter');
  expect(recordLabel('relay-1', { type: 'openai', base_url: 'https://relay.example/v1' })).toBe(
    'relay-1 (OpenAI)',
  );
});

it('shows proactive feed sources only for data connected in the App and saves nested toggles', async () => {
  const writes: Configuration[] = [];
  let feed: Record<string, unknown> = { enabled: true, notification_frequency: 'medium' };
  const { props, mount, model } = setup(
    async (path, options) => {
      if (path === '/api/proactive-feed/sources')
        return { known: true, connected_apps: ['health'] };
      if (path === '/api/config/plan') return { apply: 'live' };
      if (options?.method === 'PATCH') {
        const config = JSON.parse(String(options.body)).config;
        writes.push(config);
        feed = { ...feed, ...config.proactive_feed };
        return { config: { proactive_feed: feed }, apply: 'live' };
      }
      return {};
    },
    { proactive_feed: feed },
  );
  mount(<MemoryPage {...props} />);
  await act(flush);
  expect(screen.getByText('Phone data it may use')).toBeTruthy();
  expect(screen.queryByText('Calendar')).toBeNull();
  fireEvent.click(screen.getByRole('switch', { name: 'Health' }));
  await act(flush);
  expect(writes).toEqual([{ proactive_feed: { sources: { health: true } } }]);
  fireEvent.click(screen.getByRole('button', { name: 'Notification Frequency Medium' }));
  fireEvent.click(screen.getByRole('button', { name: 'Low' }));
  await act(flush);
  expect(writes[1]).toEqual({ proactive_feed: { notification_frequency: 'low' } });
  act(() => model.publishSave({ config: { proactive_feed: { enabled: false } } }));
  expect(screen.queryByText('Notification Frequency')).toBeNull();
  expect(screen.queryByText('Phone data it may use')).toBeNull();
});
it('shows a retry when proactive feed sources cannot be read', async () => {
  let offline = true;
  const { props, mount } = setup(
    async (path) => {
      if (path === '/api/proactive-feed/sources') {
        if (offline) throw new Error('sources offline');
        return { known: true, connected_apps: ['health'] };
      }
      return {};
    },
    { proactive_feed: { enabled: true } },
  );
  mount(<MemoryPage {...props} />);
  await act(flush);
  expect(screen.getByText('sources offline')).toBeTruthy();
  expect(screen.queryByRole('switch', { name: 'Health' })).toBeNull();
  offline = false;
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await act(flush);
  expect(screen.queryByText('sources offline')).toBeNull();
  expect(screen.getByRole('switch', { name: 'Health' })).toBeTruthy();
});
it('updates proactive feed switches when the App connects or disconnects a source', async () => {
  vi.useFakeTimers();
  const connected: string[] = [];
  const { props, mount } = setup(
    async (path) =>
      path === '/api/proactive-feed/sources' ? { known: true, connected_apps: [...connected] } : {},
    { proactive_feed: { enabled: true } },
  );
  try {
    mount(<MemoryPage {...props} />);
    await act(flush);
    expect(screen.getByText('Notification Frequency')).toBeTruthy();
    expect(screen.queryByText('Phone data it may use')).toBeNull();
    connected.push('health');
    await act(async () => vi.advanceTimersByTimeAsync(10000));
    expect(screen.getByRole('switch', { name: 'Health' })).toBeTruthy();
    connected.pop();
    await act(async () => vi.advanceTimersByTimeAsync(10000));
    expect(screen.queryByText('Phone data it may use')).toBeNull();
  } finally {
    vi.useRealTimers();
  }
});

it('hides WDA while an Android switch is staged and restores it on revert', async () => {
  const send = vi.fn(async (path: string, options?: RequestInit) => {
    const { config } = JSON.parse(String(options?.body));
    if (path === '/api/config/plan')
      return { apply: config.device.device_type === 'Android' ? 'reboot' : 'live' };
    return { apply: 'live', config };
  });
  const { model, props, mount } = setup(send, { device: { device_type: 'iOS' } });
  mount(<BasicPage {...props} />);
  fireEvent.click(screen.getByText('Device Type'));
  fireEvent.click(screen.getByText('Android'));
  await act(flush);
  expect(screen.queryByText('Input backend')).toBeNull();
  expect(send.mock.calls.some(([, options]) => options?.method === 'PATCH')).toBe(false);
  fireEvent.click(screen.getByText('Device Type'));
  fireEvent.click(screen.getByText('iOS'));
  await act(flush);
  expect(screen.getByText('Input backend')).toBeTruthy();
  model.dispose();
});

it('selects WDA for iOS and restores Bluetooth when changing platforms', async () => {
  const send = vi.fn(async (_path: string, options?: RequestInit) => {
    const config = JSON.parse(String(options?.body)).config;
    return { apply: 'live', config: { device: { device_type: 'iOS' }, ...config } };
  });
  const { model, props, mount } = setup(send, { device: { device_type: 'iOS' } });
  mount(<BasicPage {...props} />);
  fireEvent.click(screen.getByText('Input backend'));
  fireEvent.click(screen.getByText('iOS · WebDriverAgent'));
  await act(flush);
  expect(
    JSON.parse(String(send.mock.calls.filter(([, o]) => o?.method === 'PATCH').at(-1)?.[1]?.body))
      .config,
  ).toEqual({
    hid: { input_backend: 'wda' },
  });
  fireEvent.click(screen.getByText('iOS'));
  fireEvent.click(screen.getByText('Android'));
  await act(flush);
  expect(
    JSON.parse(String(send.mock.calls.filter(([, o]) => o?.method === 'PATCH').at(-1)?.[1]?.body))
      .config,
  ).toEqual({
    device: { device_type: 'Android' },
    hid: { input_backend: 'hid' },
  });
  expect(screen.queryByText('Input backend')).toBeNull();
  model.dispose();
});
