export const CONNECTION_KEYS = new Set([
  'api_key',
  'secret_id',
  'secret_key',
  'app_id',
  'base_url',
  'endpoint',
  'auth_mode',
  'project_id',
  'location',
  'workspace_id',
  'upstream_provider',
  'agent_id',
  'region',
]);
import { useEffect, useRef, useState } from 'react';
import { useAtomValue } from 'jotai';
import type { ReactNode } from 'react';
import { SwipeRow } from '../components/SwipeRow';
import type {
  Configuration,
  ConfigPatch,
  JsonObject,
  PageProps,
  ProviderRecord,
  VoiceMode,
} from '../types';
import { useSettings, section, usePageHeader } from '../hooks/settings';
import { useQuery, useSchema } from '../hooks/query';
import {
  matches,
  sectionFields,
  fieldLabel,
  optionLabel,
  optionsFor,
  placeholderFor,
} from '../lib/schema';
import type { Field } from '../lib/schema';
import { apiError, json } from '../api/client';
import { getActiveLocale, msg, resolve, t } from '../lib/i18n';
import { ChoiceRow } from '../components/choices';
import { ProviderMark, SelectedCheck } from '../components/marks';
import { Button, Group, InlineStatus, Row, Text } from '../components/ui';
import { ConfigField, FieldInput, QueryError, ValueField } from '../components/fields';
import { confirmSheet, toast } from '../components/overlays';
import { modelScope, withModelHistory } from '../state/model-history';

function savedMainProvider(model: Configuration['model']): string {
  return model?.has_saved_provider === false ? '' : model?.provider?.trim() || '';
}

export const PROVIDER_TYPES = [
  'openai',
  'openai-codex',
  'anthropic',
  'openrouter',
  'kimi',
  'kimi-cn',
  'volcengine',
  'deepseek',
  'ollama',
  'gemini',
];
export const providerLabel = (type: string) =>
  (
    ({
      openai: 'OpenAI',
      'openai-codex': 'GPT Subscription',
      anthropic: 'Anthropic',
      openrouter: 'OpenRouter',
      deepseek: 'DeepSeek',
      ollama: 'Ollama',
      gemini: 'Gemini',
      'openai-whisper': 'OpenAI Whisper',
      ltvox: 'LtVox',
      ekho: 'Ekho',
      'google-cloud': 'Google Cloud',
      'fish-audio': 'Fish Audio',
      minimax: 'MiniMax',
    }) as Record<string, string>
  )[type] ||
  resolve(
    msg(
      type === 'custom'
        ? 'model.others'
        : `${['tencent-asr', 'qwen-asr', 'alicloud', 'minimax-cn'].includes(type) ? 'voice' : 'model'}.type_${type.replaceAll('-', '_')}`,
      type,
    ),
  );
export function recordLabel(name: string, record?: ProviderRecord) {
  const type = record?.type || '';
  // A dangling model.provider with no model_providers entry used to render as
  // "openrouter ()" once providerLabel('') resolved to an empty string.
  if (!type) return name;
  const label = providerLabel(type);
  return name.toLowerCase() === type.toLowerCase() ? label : `${name} (${label})`;
}
export const DECISION_PROVIDERS = ['typesafe', 'openai', 'gemini', 'openrouter'];
export interface ModelSpec {
  reasoning?: { supported?: boolean; efforts?: string[] };
}
export interface ModelCatalogue {
  models: { id: string; name?: string; description?: string; recommended?: boolean }[];
  status?: 'missing_key' | 'auth_failed' | 'access_denied' | 'unavailable' | 'manual';
  spec?: ModelSpec;
}
export function effortChoices(spec?: ModelSpec) {
  return spec?.reasoning?.supported === false
    ? null
    : [
        '',
        ...(spec?.reasoning?.efforts?.length ? spec.reasoning.efforts : ['low', 'medium', 'high']),
      ];
}
export function newRecordName(
  record: { type: string; base_url?: unknown },
  records: Record<string, unknown>,
) {
  let base = record.type;
  if (record.type === 'openai' && record.base_url) {
    try {
      const parts = new URL(String(record.base_url)).hostname.split('.').filter(Boolean);
      let end = parts.length - 1;
      if (end > 1 && ['com', 'co', 'net', 'org', 'gov', 'edu', 'ac'].includes(parts[end - 1]))
        end--;
      base = parts[end - 1] || parts[0] || base;
    } catch {
      /* The server validates endpoint URLs. */
    }
  }
  base = base.replace(/[^A-Za-z0-9_-]/g, '-') || 'provider';
  let name = base;
  let index = 2;
  while (Object.hasOwn(records, name)) name = `${base}-${index++}`;
  return name;
}
export const recordsOf = (
  config: import('../types').Configuration,
  name: string,
): Record<string, ProviderRecord> => section(config, name) as Record<string, ProviderRecord>;
export async function selectModel(
  props: PageProps,
  provider: string,
  type: string,
  model: string,
): Promise<ConfigPatch> {
  const selection: JsonObject = { provider, model };
  const config = props.model.store.get(props.model.config);
  const previous = config?.model?.provider || '';
  const previousRecord = config?.model_providers?.[previous];
  const targetRecord = config?.model_providers?.[provider];
  const previousType = previousRecord?.type || previous;
  if (previous !== provider && config?.model?.helper_model) selection.helper_model = null;
  if (
    config?.model?.api_mode &&
    previous !== provider &&
    (previousType !== type || (previousRecord?.base_url || '') !== (targetRecord?.base_url || ''))
  )
    selection.api_mode = null;
  if (config?.model?.reasoning_effort) {
    const catalog = await props.model
      .send<ModelCatalogue>(
        `/api/models?${new URLSearchParams({
          provider: type,
          model,
          ...(config?.model_providers?.[provider] ? { record: provider } : {}),
        })}`,
      )
      .catch(() => null);
    // An effort saved during the lookup must also match the target model.
    const currentEffort = props.model.store.get(props.model.config)?.model?.reasoning_effort;
    if (
      currentEffort &&
      catalog?.spec?.reasoning &&
      !effortChoices(catalog.spec)?.includes(String(currentEffort))
    )
      selection.reasoning_effort = '';
  }
  return { model: selection };
}

/** After a main-model save, probe connectivity without blocking; failures are warnings only. */
export async function warnIfModelUnreachable(
  props: PageProps,
  values: { provider?: string; model?: string },
) {
  const provider = String(values.provider || '').trim();
  const modelId = String(values.model || '').trim();
  if (!provider || !modelId) return;
  // Merge the just-selected provider/model onto the saved model section so the
  // probe keeps temperature / reasoning_effort / … instead of zeroing them and
  // falling back to provider defaults (same shape as the manual ConnectionTest).
  const saved = section(props.model.store.get(props.model.config) || {}, 'model');
  const probe = { ...saved, provider, model: modelId };
  try {
    const response = await props.model.send<{
      ok?: boolean;
      results?: { passed: boolean; detail?: string }[];
    }>('/api/config/test', {
      method: 'POST',
      ...json({ section: 'model', values: probe }),
    });
    if (response.ok) return;
    const detail = response.results?.find((entry) => !entry.passed)?.detail?.trim();
    toast(
      detail
        ? t('model.test_failed_detail', {
            detail,
            defaultValue: '连接失败：{{detail}}',
          })
        : msg('model.test_failed_continue', '已保存，但连接测试未通过；可稍后在有网络或代理时再测'),
    );
  } catch {
    toast(
      msg('model.test_failed_continue', '已保存，但连接测试未通过；可稍后在有网络或代理时再测'),
    );
  }
}
export function ModelsPage(props: PageProps) {
  const saver = useSettings(props, msg('ui.nav_model', '模型设置'));
  const name = savedMainProvider(saver.config.model),
    record = saver.config.model_providers?.[name];
  const decision = section(saver.config, 'decision');
  const on = !!(decision.enabled && decision.has_api_key);
  return (
    <div className="ds-screen">
      <Group>
        <Row
          label={msg('model.main', '主模型')}
          chevron
          onPress={() => props.navigate('/model/main')}
        >
          <span className="ds-row__value-with-mark">
            {record && <ProviderMark type={record.type} />}
            {name ? (
              // Provider over model, each on its own line: a wrapped
              // "provider · model" kept the full width and left a gap by the mark.
              <span className="ds-row__value-stack">
                <Text value={recordLabel(name, record)} className="ds-row__value" />
                {saver.config.model?.model && (
                  <Text value={saver.config.model.model} className="ds-row__value" />
                )}
              </span>
            ) : (
              <Text value={msg('model.not_set', '未设置')} className="ds-row__value" />
            )}
          </span>
        </Row>
      </Group>
      <Group caption={msg('model.section_auxiliary', '辅助模型（可选）')}>
        <Row
          label={msg('model.decision', '决策模型')}
          value={on ? msg('model.decision_on', '已开启') : msg('model.decision_off', '未开启')}
          tone={on ? 'success' : undefined}
          chevron
          onPress={() => props.navigate('/model/decision')}
        />
      </Group>
    </div>
  );
}

export function MainModelPage(props: PageProps) {
  const saver = useSettings(props, msg('model.main', '主模型'), '/model');
  const model = section(saver.config, 'model');
  const provider = savedMainProvider(saver.config.model);
  const record = saver.config.model_providers?.[provider];
  const type = record?.type || provider;
  const recordName = record ? provider : '';
  const catalogue = useQuery(
    (signal) =>
      type && model.model
        ? props.model.send<ModelCatalogue>(
            `/api/models?${new URLSearchParams({
              provider: type,
              model: String(model.model || ''),
              ...(recordName ? { record: recordName } : {}),
            })}`,
            { signal },
          )
        : Promise.resolve({ models: [] } as ModelCatalogue),
    [props.model, type, model.model, recordName, record?.base_url],
  );
  const efforts = effortChoices(catalogue.data?.spec);
  const numberField = (
    key: string,
    label: import('../types').TextSpec,
    help: import('../types').TextSpec,
    nullable = false,
  ) => (
    <ValueField
      key={key}
      inline
      label={label}
      description={help}
      saved={model[key]}
      placeholder={nullable ? resolve(msg('model.auto', '自动')) : ''}
      inputMode={nullable ? 'decimal' : 'numeric'}
      parse={(text) =>
        text === '' && nullable
          ? null
          : text !== '' &&
              Number.isFinite(Number(text)) &&
              Number(text) >= 0 &&
              (nullable ? Number(text) <= 2 : Number.isInteger(Number(text)))
            ? Number(text)
            : undefined
      }
      onCommit={(value) => saver.change(`model.${key}`, { model: { [key]: value } })}
    />
  );
  return (
    <div className="ds-screen">
      <Group>
        <Row
          label={msg('model.provider', '主模型提供商')}
          chevron
          onPress={() => props.navigate('/model/providers')}
        >
          <span className="ds-row__value-with-mark">
            {type && <ProviderMark type={type} />}
            <Text
              value={
                record
                  ? recordLabel(provider, record)
                  : provider
                    ? providerLabel(provider)
                    : msg('model.not_set', '未设置')
              }
              className="ds-row__value"
            />
          </span>
        </Row>
      </Group>
      {provider && (
        <Group caption={msg('model.section_model', '模型配置')}>
          <MainModelField props={props} saver={saver} model={model} type={type} />
        </Group>
      )}
      <Group caption={msg('model.section_parameters', '参数设置')}>
        {type !== 'openai-codex' &&
          numberField(
            'temperature',
            msg('model.temperature', '温度'),
            msg('model.temperature_help', '越高回答越发散；留空表示使用模型默认值'),
            true,
          )}
        {efforts ? (
          <ChoiceRow
            label={msg('model.reasoning_effort', '推理强度')}
            selected={String(model.reasoning_effort || '')}
            options={efforts.map((value) => ({
              value,
              label: msg(
                value ? `model.effort_${value}` : 'model.effort_auto',
                value || '自动（默认）',
              ),
            }))}
            onSelect={(value) =>
              saver.change('model.reasoning_effort', { model: { reasoning_effort: value } })
            }
          />
        ) : (
          <Row
            label={msg('model.reasoning_effort', '推理强度')}
            value={msg('model.effort_unsupported', '不支持')}
          />
        )}
        {type !== 'openai-codex' &&
          numberField(
            'max_response_tokens',
            msg('model.max_response_tokens', '最大响应 Token 数'),
            msg('model.max_response_tokens_help', '0 表示不设上限，使用提供商默认值'),
          )}
      </Group>
      <Group caption={msg('model.section_context', '上下文限制')}>
        {numberField(
          'context_window',
          msg('model.context_window', '上下文窗口（Token）'),
          msg('model.auto_help', '0 表示自动，使用提供商公布的数值'),
        )}
        {numberField(
          'model_max_output_tokens',
          msg('model.max_output', '提供商输出上限（Token）'),
          msg('model.auto_help', '0 表示自动，使用提供商公布的数值'),
        )}
      </Group>
      {provider && <ConnectionTest props={props} section="model" values={model} />}
    </div>
  );
}
export function ConnectionTest({
  props,
  section: sectionName,
  values,
}: {
  props: PageProps;
  section: string;
  values: Record<string, unknown>;
}) {
  const [busy, setBusy] = useState(false);
  return (
    <div className="ds-group">
      <Button
        className="ds-card-action"
        action={`test-${sectionName}-connection`}
        disabled={busy}
        aria-busy={busy || undefined}
        onClick={async () => {
          setBusy(true);
          try {
            const response = await props.model.send<{
              ok: boolean;
              results?: { passed: boolean; detail?: string }[];
            }>('/api/config/test', { method: 'POST', ...json({ section: sectionName, values }) });
            if (response.ok) {
              toast(msg('model.test_passed', '连接成功'));
              return;
            }
            const detail = response.results?.find((entry) => !entry.passed)?.detail?.trim();
            toast(
              detail
                ? t('model.test_failed_detail', {
                    detail,
                    defaultValue: '连接失败：{{detail}}',
                  })
                : msg('model.test_failed', '连接失败'),
            );
          } catch (error) {
            toast(apiError(error).message);
          } finally {
            setBusy(false);
          }
        }}
      >
        <Text value={busy ? msg('model.testing', '正在测试…') : msg('model.test', '测试连接')} />
      </Button>
    </div>
  );
}
const codexLoginPath = '/api/models/openai-codex/login';

export function useCodexStatus(model: PageProps['model'], record: string) {
  return useQuery(
    (signal) =>
      record
        ? model.send<{ connected: boolean; skydive_eligible: boolean }>(codexLoginPath, {
            method: 'POST',
            ...json({ action: 'status', record }),
            signal,
          })
        : Promise.resolve({ connected: false, skydive_eligible: false }),
    [model, record],
  );
}

function CodexLogin({
  props,
  name,
  existing,
  save,
}: {
  props: PageProps;
  name: string;
  existing: boolean;
  save: (name: string) => Promise<boolean>;
}) {
  const { model } = props;
  const status = useCodexStatus(model, existing ? name : '');
  const [code, setCode] = useState('');
  const [loginError, setLoginError] = useState('');
  const [busy, setBusy] = useState(false);
  const active = useRef<AbortController | null>(null);
  useEffect(() => () => active.current?.abort(), []);

  function cancel() {
    active.current?.abort();
    active.current = null;
    setBusy(false);
    setCode('');
  }

  async function login() {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller;
    const { signal } = controller;
    const send = <T,>(body: JsonObject) =>
      model.send<T>(codexLoginPath, { method: 'POST', ...json(body), signal });
    setLoginError('');
    setBusy(true);
    try {
      const { session, user_code, interval } = await send<{
        session: string;
        user_code: string;
        interval: number;
      }>({ action: 'start', record: name });
      if (signal.aborted) return;
      setCode(user_code);
      while (!signal.aborted) {
        await new Promise((resolve) => setTimeout(resolve, interval * 1000));
        if (signal.aborted) return;
        const { ready } = await send<{ ready: boolean }>({ action: 'poll', session });
        if (!ready || signal.aborted) continue;
        setCode('');
        if (!existing && !(await save(name))) return;
        if (signal.aborted) return;
        await send({ action: 'finish', session });
        if (!signal.aborted) {
          toast(msg('model.codex_connected', '已登录 ChatGPT'));
          props.navigate(`/model/models?provider=${encodeURIComponent(name)}`, { replace: true });
        }
        return;
      }
    } catch (error) {
      if (!signal.aborted) {
        const failure = apiError(error);
        setLoginError(
          failure.code === 'unsupported_country_region_territory'
            ? resolve(
                msg('model.codex_region', 'OpenAI 不支持从设备当前网络所在的国家或地区登录。'),
              )
            : failure.message,
        );
      }
    } finally {
      if (active.current === controller) {
        active.current = null;
        setBusy(false);
        setCode('');
      }
    }
  }
  return (
    <>
      <QueryError inGroup {...status} />
      {loginError && <InlineStatus error message={loginError} />}
      {code ? (
        <>
          <Row
            label={msg('model.codex_code', '一次性设备码')}
            value={code}
            description={msg(
              'model.codex_help',
              '在 OpenAI 页面输入此码并授权，然后返回此页面。请勿分享设备码。',
            )}
            descriptionFlush
          />
          <a
            className="local-agent-link"
            href="https://auth.openai.com/codex/device"
            target="_blank"
            rel="noopener noreferrer"
          >
            auth.openai.com/codex/device
          </a>
          <Row
            label={msg('model.codex_wait', '等待授权…')}
            value={msg('action.cancel', '取消')}
            onPress={cancel}
          />
        </>
      ) : (
        <Row
          label={
            status.data?.connected
              ? msg('model.codex_connected', '已登录 ChatGPT')
              : msg('model.codex_login', '登录 ChatGPT')
          }
          description={msg('model.codex_hint', '使用包含 Codex 的 ChatGPT 订阅，无需 API Key。')}
          descriptionFlush
          disabled={busy}
          loading={busy}
          value={status.data?.connected ? msg('model.codex_again', '重新登录') : undefined}
          chevron
          onPress={() => void login()}
        />
      )}
    </>
  );
}

export function ProviderForm({
  props,
  recordSection,
  type,
  existingName: initialName,
  mode,
  back,
  onSaved,
  afterSavePath,
  actions,
}: {
  props: PageProps;
  recordSection: string;
  type: string;
  existingName?: string;
  mode?: VoiceMode;
  back: string;
  /** `complete`: every secret this provider asks for is typed or stored. */
  onSaved?: (name: string, complete: boolean) => Promise<void>;
  afterSavePath?: (name: string) => string;
  actions?: ReactNode;
}) {
  const saver = useSettings(props, msg('model.edit_provider_title', '编辑提供商'), back, false);
  // An Agent reload can fail after the record was written. Retry that same record.
  const [createdName, setCreatedName] = useState<string>();
  const existingName = initialName || createdName;
  const records = recordsOf(saver.config, recordSection),
    existing = records[existingName || ''];
  const [draft, setDraft] = useState<JsonObject>({ type });
  const [busy, setBusy] = useState(false);
  const [providerType, setProviderType] = useState(type === 'custom' ? 'openai' : type);
  const subscription = recordSection === 'model_providers' && providerType === 'openai-codex';
  const schema = useSchema(props.model);
  const voiceTypeOption =
    recordSection === 'voice_model_providers'
      ? sectionFields(schema.data, recordSection)
          .find((field) => field.key === 'type')
          ?.enum?.find((option) => option.value === type)
      : undefined;
  const label = voiceTypeOption
    ? resolve(optionLabel(recordSection, 'type', voiceTypeOption))
    : providerLabel(type);
  const title =
    existing && !voiceTypeOption
      ? recordLabel(existingName || '', existing)
      : existingName && existingName !== type
        ? `${existingName} (${label})`
        : label;
  const values = { ...existing, ...draft, type: providerType };
  const ctx = Object.fromEntries(
    Object.entries(values).map(([key, value]) => [`${recordSection}.${key}`, value]),
  );
  ctx['agent.input_mode'] = mode || saver.config.agent?.input_mode || '';
  const fields = sectionFields(schema.data, recordSection).filter(
    (field) =>
      field.key !== 'type' &&
      field.key !== 'model' &&
      (recordSection === 'model_providers' || CONNECTION_KEYS.has(field.key)) &&
      matches(field.visibleWhen, ctx),
  );
  const fallback: Field[] = [{ key: 'api_key', secret: true }, { key: 'base_url' }];
  const shown = subscription
    ? []
    : fields.length
      ? fields
      : recordSection === 'model_providers'
        ? fallback
        : [];
  const touched =
    !!createdName ||
    (!existing && recordSection === 'model_providers' && type !== 'custom') ||
    providerType !== (type === 'custom' ? 'openai' : type) ||
    Object.keys(draft).length > 1 ||
    (!existing && shown.length === 0 && !!schema.data);
  async function saveRecord(name: string, record: JsonObject) {
    const patch: ConfigPatch = { [recordSection]: { [name]: record } };
    const outcome = await saver.apply(`${recordSection}.${name}`, patch, {
      onPersistedError: () => {
        if (!existingName) setCreatedName(name);
      },
    });
    if (outcome === 'saved' && !existingName) setCreatedName(name);
    return outcome === 'saved';
  }
  async function submit() {
    if (busy || subscription || !schema.data) return;
    const record: JsonObject = { type: providerType };
    for (const field of shown) {
      const value = draft[field.key];
      if (value === undefined || (field.secret && value === '')) continue;
      record[field.key] = value;
    }
    const name =
      existingName || newRecordName({ type: providerType, base_url: record.base_url }, records);
    setBusy(true);
    try {
      if (await saveRecord(name, record)) {
        await onSaved?.(
          name,
          shown.every(
            (field) => !field.secret || record[field.key] || existing?.[`has_${field.key}`],
          ),
        );
        props.navigate(afterSavePath?.(name) || back, { replace: true });
      }
    } finally {
      setBusy(false);
    }
  }
  usePageHeader(
    props,
    existing ? msg('model.edit_provider_title', '编辑提供商') : label,
    !subscription && touched && !busy,
    submit,
    'live',
    back,
  );
  return (
    <div className="ds-screen">
      <QueryError {...schema} />
      <form
        onSubmit={(event) => {
          event.preventDefault();
          void submit();
        }}
      >
        <Group joined>
          <div className="page__intro page__intro--in-card">
            <ProviderMark type={type} tile />
            <Text value={title} className="page__title" />
          </div>
          {subscription && (
            <CodexLogin
              props={props}
              name={existingName || newRecordName({ type: providerType }, records)}
              existing={!!existing}
              save={(name) => saveRecord(name, { type: providerType })}
            />
          )}
          {type === 'custom' && (
            <div className="ds-form-card">
              <Text
                value={msg('model.interface_type', '接口类型')}
                className="ds-form-card__title"
              />
              <ChoiceRow
                label={msg('model.interface_type', '接口类型')}
                leading={<ProviderMark type={providerType} />}
                layout="cards"
                selected={providerType}
                options={['openai', 'anthropic'].map((value) => ({
                  value,
                  label: msg(`model.relay_${value}`, `${providerLabel(value)} 兼容`),
                  leading: <ProviderMark type={value} />,
                }))}
                outlined
                chevron
                className="ds-row--outlined"
                onSelect={setProviderType}
                disabled={busy}
              />
            </div>
          )}
          {shown.map((field) => {
            const value = draft[field.key] ?? (field.secret ? '' : existing?.[field.key]) ?? '';
            const options = optionsFor(field, providerType);
            return field.widget === 'select' ||
              (field.selectWhen && matches(field.selectWhen, ctx)) ? (
              <div className="ds-form-card" key={field.key}>
                <Text value={fieldLabel(recordSection, field)} className="ds-form-card__title" />
                <ChoiceRow
                  label={fieldLabel(recordSection, field)}
                  options={options.map((option) => ({
                    value: String(option.value),
                    label: option.label || String(option.value),
                  }))}
                  selected={String(value)}
                  disabled={busy}
                  outlined
                  chevron
                  className="ds-row--outlined"
                  onSelect={(value) =>
                    setDraft((previous) => ({ ...previous, [field.key]: value }))
                  }
                />
              </div>
            ) : (
              <FieldInput
                key={field.key}
                label={
                  recordSection === 'model_providers' && field.key === 'api_key'
                    ? msg('model.api_key', 'API Key')
                    : recordSection === 'model_providers' && field.key === 'base_url'
                      ? msg('model.base_url', 'Base URL')
                      : fieldLabel(recordSection, field)
                }
                secret={field.secret}
                revealed
                value={String(value)}
                disabled={busy}
                placeholder={
                  field.secret && existing?.[`has_${field.key}`]
                    ? resolve(msg('model.api_key_saved', '已保存，留空保持不变'))
                    : recordSection === 'model_providers' && field.key === 'api_key'
                      ? resolve(
                          providerType === 'ollama'
                            ? msg('model.api_key_optional', '可选')
                            : msg('model.api_key_placeholder', '请输入 API Key'),
                        )
                      : recordSection === 'model_providers' && field.key === 'base_url'
                        ? resolve(
                            type === 'custom'
                              ? msg('model.base_url_placeholder', 'https://example.com/v1')
                              : msg('model.base_url_optional', '可选，留空使用官方地址'),
                          )
                        : placeholderFor(field, ctx)
                }
                onChange={(value) =>
                  setDraft((previous) => ({
                    ...previous,
                    [field.key]: field.widget === 'number' ? Number(value) : value,
                  }))
                }
              />
            );
          })}
        </Group>
      </form>
      {actions}
    </div>
  );
}
export function ProvidersPage(props: PageProps) {
  const saver = useSettings(props, msg('model.provider', '主模型提供商'), '/model/main');
  const records = saver.config.model_providers || {};
  return (
    <div className="ds-screen">
      {Object.keys(records).length > 0 && (
        <Group caption={msg('model.configured', '已配置')} captionMarker="success">
          {Object.entries(records)
            .sort(([a], [b]) => a.localeCompare(b))
            .map(([name, record]) => (
              <SwipeRow
                key={name}
                action={`delete-provider-${name}`}
                lockedLabel={
                  saver.config.model?.provider === name ? msg('model.in_use', '使用中') : undefined
                }
                onLocked={() =>
                  toast(msg('model.in_use_hint', '正在使用的配置不能删除，请先切换到其他提供商。'))
                }
                onDelete={() => void deleteProvider(saver, 'model_providers', name)}
              >
                <Row
                  label={recordLabel(name, record)}
                  leading={<ProviderMark type={record.type} />}
                  description={hostOf(record.base_url)}
                  chevron
                  action={`edit-provider-${name}`}
                  onPress={() =>
                    props.navigate(`/model/providers/edit?name=${encodeURIComponent(name)}`)
                  }
                >
                  {saver.config.model?.provider === name && <SelectedCheck />}
                </Row>
              </SwipeRow>
            ))}
        </Group>
      )}
      <Group caption={msg('model.unconfigured', '未配置')} captionMarker="muted">
        {PROVIDER_TYPES.filter(
          (type) => !Object.values(records).some((record) => record.type === type),
        ).map((type) => (
          <Row
            key={type}
            label={providerLabel(type)}
            leading={<ProviderMark type={type} />}
            className="ds-row--muted"
            chevron
            onPress={() => props.navigate(`/model/providers/edit?type=${type}`)}
          />
        ))}
        <Row
          label={msg('model.others', '其他')}
          labelTone="accent"
          leading={<ProviderMark type="custom" />}
          onPress={() => props.navigate('/model/providers/edit?type=custom')}
        />
      </Group>
    </div>
  );
}
/** Both model IDs use the selected provider's catalogue and credentials. */
function MainModelField({
  props,
  saver,
  model,
  type,
  switching = false,
}: {
  props: PageProps;
  saver: ReturnType<typeof useSettings>;
  model: Record<string, unknown>;
  type: string;
  switching?: boolean;
}) {
  const localeRevision = useAtomValue(props.model.locale);
  const provider = String(model.provider || '');
  const record = saver.config.model_providers?.[provider];
  const catalog = useQuery(
    (signal) =>
      type
        ? props.model.send<ModelCatalogue>(
            `/api/models?${new URLSearchParams({
              provider: type,
              locale: getActiveLocale(),
              ...(record ? { record: provider } : {}),
            })}`,
            { signal },
          )
        : Promise.resolve({ models: [] } as ModelCatalogue),
    [type, provider, !!record, record?.base_url, record?.has_api_key, props.model, localeRevision],
  );
  const suggestions = (catalog.data?.models || []).map((entry) =>
    entry.recommended
      ? {
          ...entry,
          name: entry.name || entry.id,
          description: [resolve(msg('provider.recommended', '推荐')), entry.description || '']
            .filter(Boolean)
            .join(' · '),
        }
      : entry,
  );
  const status = catalog.data?.status;
  const catalogMessage =
    status === 'auth_failed'
      ? msg('model.catalog_auth_failed', '厂商拒绝了 API Key，请核对密钥')
      : status === 'access_denied'
        ? msg('model.catalog_access_denied', '当前凭证无权访问厂商模型列表')
        : undefined;
  return (
    <>
      <QueryError inGroup {...catalog} />
      <ValueField
        key={provider}
        label={msg('model.model', '模型')}
        saved={model.model}
        action="main-model"
        placeholder={resolve(msg('model.custom_model_placeholder', '输入模型 ID'))}
        description={msg(
          'model.main_model_help',
          '输入时显示该厂商模型建议，也可填写列表外的模型 ID',
        )}
        suggestions={suggestions}
        status={catalogMessage}
        showAllOnFocus
        onCommit={async (value) => {
          const next = String(value || '').trim();
          if (!next) return 'invalid';
          const outcome = await saver.apply(
            'model.model',
            await selectModel(props, provider, type, next),
          );
          if (outcome === 'saved') {
            if (switching) props.navigate('/model/main', { replace: true });
            void warnIfModelUnreachable(props, { provider, model: next });
          }
          return outcome;
        }}
      />
      {!switching && (
        <ValueField
          key={`helper:${provider}`}
          label={msg('config.fields.model.helper_model.label', '辅助模型')}
          saved={model.helper_model}
          action="helper-model"
          placeholder={String(model.model || resolve(msg('model.main', '主模型')))}
          description={msg(
            'config.fields.model.helper_model.help',
            '处理委派路由、视觉判断、记忆和摘要。请选择支持图像和 JSON 的模型，留空时使用主模型。',
          )}
          suggestions={suggestions}
          showAllOnFocus
          onCommit={(value) =>
            saver.change('model.helper_model', { model: { helper_model: value || null } })
          }
        />
      )}
    </>
  );
}

export function ModelPicker(props: PageProps) {
  // Kept for /model/models deep links; same combobox as the main model page.
  const saver = useSettings(props, msg('model.model', '模型'), '/model/main');
  const selected = saver.config.model || {};
  const requested = props.route.query?.provider || '';
  const switching = requested !== selected.provider && !!saver.config.model_providers?.[requested];
  const model = switching ? { ...selected, provider: requested, model: '' } : selected;
  const record = saver.config.model_providers?.[model.provider || ''];
  const type = record?.type || model.provider || '';
  return (
    <div className="ds-screen">
      <Group caption={switching ? recordLabel(requested, record) : undefined}>
        <MainModelField
          props={props}
          saver={saver}
          model={model}
          type={type}
          switching={switching}
        />
      </Group>
    </div>
  );
}
export function DecisionPage(props: PageProps) {
  const saver = useSettings(props, msg('model.decision', '决策模型'), '/model');
  const decision = section(saver.config, 'decision');
  const provider = String(decision.provider || 'typesafe');
  const history = useAtomValue(props.model.modelHistory);
  const scope = modelScope('decision', provider, decision);
  const catalog = useQuery(
    (signal) =>
      provider === 'openrouter'
        ? props.model.send<ModelCatalogue>(
            '/api/models?provider=openrouter&output_modalities=decisions&order=top-weekly',
            { signal },
          )
        : Promise.resolve({ models: [] }),
    [props.model, provider],
  );
  async function choose(value: string) {
    if (value === provider) return;
    const patch: JsonObject = { provider: value, base_url: null, model: null };
    if (decision.has_api_key || decision.enabled) {
      if (
        !(await confirmSheet({
          title: msg('model.decision_switch_title', '切换决策模型提供商？'),
          body: msg(
            'model.decision_switch_body',
            '已保存的 API Key 会被清除，决策模型会先关闭，填写新提供商的 API Key 后再开启。',
          ),
        }))
      )
        return;
      patch.api_key = '';
      patch.enabled = false;
    }
    await saver.change('decision.provider', { decision: patch });
  }
  return (
    <div className="ds-screen">
      <Group
        note={msg(
          'model.decision_enabled_help',
          '开启后，固定流程里的判断同时问决策模型和辅助模型，优先采用决策模型有把握的答案。',
        )}
      >
        <ConfigField
          section="decision"
          field={{ key: 'enabled', widget: 'boolean' }}
          value={decision.enabled}
          save={(value) => {
            if (value && !decision.has_api_key) {
              toast(msg('model.decision_key_required', '请先填写 API Key'));
              return Promise.resolve('invalid');
            }
            return saver.change('decision.enabled', { decision: { enabled: value } });
          }}
        />
      </Group>
      <Group>
        <ChoiceRow
          label={msg('model.decision_provider', '提供商')}
          selected={provider}
          options={DECISION_PROVIDERS.map((value) => ({
            value,
            label:
              value === 'openrouter'
                ? 'OpenRouter'
                : msg(`model.decision_provider_${value}`, value),
          }))}
          chevron
          onSelect={choose}
        />
      </Group>
      <Group key={provider}>
        <ValueField
          label={msg('model.decision_api_key', '决策模型 API Key')}
          secret
          description={msg(`model.decision_provider_${provider}_help`, '')}
          saved=""
          placeholder={resolve(
            msg(
              decision.has_api_key ? 'model.api_key_saved' : 'model.api_key_placeholder',
              '请输入 API Key',
            ),
          )}
          onCommit={(value) => saver.change('decision.api_key', { decision: { api_key: value } })}
        />
      </Group>
      {provider === 'openrouter' && (
        <>
          <Group>
            <ValueField
              label={msg('config.fields.decision.model.label', '决策模型')}
              saved={decision.model}
              action="decision-model"
              placeholder="~typesafe/jev-latest"
              description={msg(
                'model.decision_openrouter_model_help',
                '留空默认使用 Jev；输入时显示模型建议，也可填写其他模型 ID',
              )}
              suggestions={withModelHistory(catalog.data?.models || [], history[scope])}
              onCommit={(value) =>
                saver.change('decision.model', { decision: { model: value || null } })
              }
            />
          </Group>
          <Group>
            <ValueField
              label={msg('config.fields.decision.base_url.label', '决策模型 Base URL')}
              saved={decision.base_url}
              placeholder="https://openrouter.ai/api/v1"
              description={msg('model.decision_base_url_help', '留空使用官方地址')}
              onCommit={(value) =>
                saver.change('decision.base_url', { decision: { base_url: value || null } })
              }
            />
          </Group>
        </>
      )}
      <Group>
        <ValueField
          inline
          description={msg(
            'model.decision_min_confidence_help',
            '低于该值的判断交回辅助模型，默认 0.8',
          )}
          label={msg('model.decision_min_confidence', '最低置信度')}
          saved={decision.min_confidence}
          parse={(value) =>
            value === ''
              ? null
              : Number.isFinite(Number(value)) && Number(value) >= 0 && Number(value) <= 1
                ? Number(value)
                : undefined
          }
          onCommit={(value) =>
            saver.change('decision.min_confidence', { decision: { min_confidence: value } })
          }
        />
      </Group>
      {!!decision.has_api_key && (
        <ConnectionTest props={props} section="decision" values={decision} />
      )}
    </div>
  );
}

export async function deleteProvider(
  saver: ReturnType<typeof useSettings>,
  recordSection: string,
  name: string,
) {
  if (
    await confirmSheet({
      title: msg('model.delete_config', '删除配置'),
      body: msg('model.delete_body', '已保存的 API Key 等连接信息会一并删除，之后需要重新配置。'),
      danger: true,
      confirmLabel: msg('action.delete', '删除'),
    })
  )
    await saver.change(`${recordSection}.${name}`, { [recordSection]: { [name]: null } });
}
function hostOf(value: unknown) {
  if (!value) return undefined;
  try {
    return new URL(String(value)).host;
  } catch {
    return String(value);
  }
}
export function ProviderEditPage(props: PageProps) {
  const saver = useSettings(
    props,
    msg('model.edit_provider_title', '编辑提供商'),
    '/model/providers',
    false,
  );
  const existingName = props.route.query?.name;
  const record = saver.config.model_providers?.[existingName || ''];
  const type = record?.type || props.route.query?.type || 'openai';
  const modelPickerPath = (name: string) => `/model/models?provider=${encodeURIComponent(name)}`;
  return (
    <ProviderForm
      props={props}
      recordSection="model_providers"
      type={type}
      existingName={existingName}
      back="/model/providers"
      afterSavePath={modelPickerPath}
      actions={
        existingName && record && saver.config.model?.provider !== existingName ? (
          <>
            <div className="page__footer page__footer--stack">
              <Button
                variant="secondary"
                block
                onClick={() => props.navigate(modelPickerPath(existingName))}
              >
                <Text value={msg('model.use_provider', '设为主模型提供商')} />
              </Button>
            </div>
            <Group>
              <Row
                label={msg('model.delete_config', '删除配置')}
                labelTone="danger"
                className="ds-row--centered"
                action="delete-provider"
                onPress={async () => {
                  await deleteProvider(saver, 'model_providers', existingName);
                  if (!props.model.store.get(props.model.config)?.model_providers?.[existingName])
                    props.navigate('/model/providers');
                }}
              />
            </Group>
          </>
        ) : undefined
      }
    />
  );
}
