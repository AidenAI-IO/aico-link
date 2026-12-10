import { afterEach, describe, expect, it, vi } from 'vitest';
import { createHash, randomBytes } from 'node:crypto';
import { Blob as NodeBlob } from 'node:buffer';
import { sha256Hex } from '../lib/checksum';
import { createMaintenanceRequestID } from '../lib/maintenance';
import { readArchiveHeader, uploadBrowserChunks } from '../lib/transfers';
import { createBackupEngine } from '../lib/backup';
import { request } from '../api/client';
import { connect } from '../api/wifi';
import { wifiEndpoint } from '../pages/MCP';
import { createRouter } from '../app/router';
import { routeTransitionDirection } from '../app/App';
import { displayDefault } from '../lib/schema';
import {
  currentNetworks,
  otherNetworks,
  parseSecuredSsids,
  proxyChangeRequest,
  wifiSignalLevel,
} from '../api/wifi';
import {
  processLogChunk,
  buildMessageDiffOps,
  buildLineDiffRows,
  imageUrlFromPart,
  isValidLogFileName,
} from '../lib/logs';
import type { LogParser } from '../lib/logs';
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});
it('produces HTTP-safe UUIDs and SHA-256 hashes at padding and chunk boundaries', async () => {
  for (let index = 0; index < 20; index++)
    expect(createMaintenanceRequestID({})).toMatch(
      /^[\da-f]{8}-[\da-f]{4}-4[\da-f]{3}-[89ab][\da-f]{3}-[\da-f]{12}$/,
    );
  for (const size of [0, 1, 3, 55, 56, 63, 64, 65, 127, 128, 4096, 4 * 1024 * 1024]) {
    const bytes = randomBytes(size);
    expect(await sha256Hex(bytes, undefined)).toBe(
      createHash('sha256').update(bytes).digest('hex'),
    );
  }
});
it('bounds archive headers and uploads only one authenticated chunk at a time', async () => {
  const header = {
    format: 'aico-backup',
    version: 1,
    protection: { algorithm: 'sha256-chunked', kdf: 'none', chunk_size: 1024 * 1024 },
    created_at: '2026-11-24T00:00:00Z',
  };
  const bytes = new TextEncoder().encode(JSON.stringify(header));
  const prefix = new Uint8Array(14);
  prefix.set(new TextEncoder().encode('AICOBKP1'));
  const view = new DataView(prefix.buffer);
  view.setUint16(8, 1);
  view.setUint32(10, bytes.length);
  const file = new NodeBlob([prefix, bytes]) as unknown as Blob;
  expect(await readArchiveHeader(file)).toEqual(header);
  view.setUint32(10, 65537);
  await expect(readArchiveHeader(new NodeBlob([prefix, bytes]) as unknown as Blob)).rejects.toThrow(
    'manifest_invalid',
  );
  const sequence: string[] = [];
  let uploaded = 0;
  await uploadBrowserChunks(
    new NodeBlob(['abcdefg']) as unknown as Blob,
    3,
    async (index, chunk, hash) => {
      sequence.push(`send${index}`);
      expect(hash).toBe(createHash('sha256').update(chunk).digest('hex'));
      return index;
    },
    async (index, offset) => {
      sequence.push(`ack${index}`);
      uploaded = offset;
    },
  );
  expect(sequence).toEqual(['send0', 'ack0', 'send1', 'ack1', 'send2', 'ack2']);
  expect(uploaded).toBe(7);
});
it('serializes config, locale and TOML writes while reads continue after a failure', async () => {
  let release!: () => void;
  const started: string[] = [];
  const fetcher = vi.fn(async (path: string, options?: RequestInit) => {
    started.push(path);
    if (options?.body === 'first')
      await new Promise<void>((resolve) => {
        release = resolve;
      });
    return new Response(JSON.stringify({ persisted: true, state: 'pending' }), {
      status: options?.body === 'first' ? 503 : 200,
    });
  });
  vi.stubGlobal('fetch', fetcher);
  const first = request('/api/config', { method: 'PATCH', body: 'first' });
  const rejected = expect(first).rejects.toMatchObject({ status: 503, persisted: true });
  const second = request('/api/config/locale', { method: 'PUT' });
  const third = request('/api/config/backup', { method: 'PUT' });
  await request('/api/config/application');
  expect(started).toEqual(['/api/config/application', '/api/config']);
  release();
  await rejected;
  await Promise.all([second, third]);
  expect(started.slice(-2)).toEqual(['/api/config/locale', '/api/config/backup']);
  vi.stubGlobal('fetch', async () => new Response('null', { status: 200 }));
  expect(await request('/api/test')).toEqual({});
});
it('releases the config write queue when a response body stalls', async () => {
  vi.useFakeTimers();
  const signals: AbortSignal[] = [];
  let call = 0;
  vi.stubGlobal('fetch', async (_path: string, options?: RequestInit) => {
    call++;
    if (call === 1) {
      signals.push(options?.signal as AbortSignal);
      return { ok: true, status: 200, statusText: '', text: () => new Promise<string>(() => {}) };
    }
    return new Response(JSON.stringify({ ok: true }));
  });
  try {
    const first = request('/api/config', { method: 'PATCH', body: '{}' });
    const failed = expect(first).rejects.toMatchObject({ code: 'request_timeout' });
    const second = request('/api/config/locale', { method: 'PUT', body: '{}' });
    await vi.advanceTimersByTimeAsync(30000);
    await failed;
    await expect(second).resolves.toEqual({ ok: true });
    expect(signals[0].aborted).toBe(true);
    expect(call).toBe(2);
  } finally {
    vi.useRealTimers();
  }
});
it('bounds Wi-Fi task polling by the task deadline when a status response stalls', async () => {
  vi.useFakeTimers();
  const signals: AbortSignal[] = [];
  vi.stubGlobal('fetch', async (path: string, options?: RequestInit) => {
    if (path === '/api/network/wifi/connection')
      return new Response(
        JSON.stringify({ status: 'running', task_id: 'task-1', deadline_seconds: 1 }),
      );
    signals.push(options?.signal as AbortSignal);
    return {
      ok: true,
      status: 200,
      statusText: '',
      text: () => new Promise<string>(() => {}),
    } as Response;
  });
  try {
    const result = connect({ ssid: 'Aico' });
    const failed = expect(result).rejects.toMatchObject({ code: 'request_timeout' });
    await vi.advanceTimersByTimeAsync(6000);
    await failed;
    expect(signals).toHaveLength(1);
    expect(signals[0].aborted).toBe(true);
  } finally {
    vi.useRealTimers();
  }
});
it('generates MCP URLs only when a TLS endpoint is available', () => {
  expect(wifiEndpoint({ hostname: 'aico.local', protocol: 'http:', port: '' }, '192.168.1.2')).toBe(
    '',
  );
  expect(
    wifiEndpoint({ hostname: 'aico.local', protocol: 'http:', port: '' }, '192.168.1.2', 443),
  ).toBe('https://192.168.1.2:443/mcp');
  expect(wifiEndpoint({ hostname: 'aico.local', protocol: 'https:', port: '8443' }, '', 443)).toBe(
    'https://aico.local:8443/mcp',
  );
});
it('decodes route metadata and leaves download, external, and standalone page links alone', async () => {
  window.history.replaceState({}, '', '/');
  const render = vi.fn();
  const router = createRouter({
    routes: [
      { path: '/', name: 'home' },
      { path: '/wifi/:ssid', name: 'network' },
    ],
    render,
  });
  await router.start();
  await router.navigate('/wifi/Aico%20IoT?focus=password');
  expect(router.current()).toMatchObject({
    name: 'network',
    params: { ssid: 'Aico IoT' },
    query: { focus: 'password' },
  });
  await router.navigate('/wifi/%E0');
  expect(router.current()?.name).toBe('home');
  expect(render).toHaveBeenLastCalledWith(expect.anything(), { uaTransition: false });
  const swipeBack = new PopStateEvent('popstate');
  Object.defineProperty(swipeBack, 'hasUAVisualTransition', { value: true });
  window.dispatchEvent(swipeBack);
  await Promise.resolve();
  expect(render).toHaveBeenLastCalledWith(expect.anything(), { uaTransition: true });
  for (const [href, download, target] of [
    ['/api/backup/jobs/a/archive', 'backup', ''],
    ['/webtty/', '', '_blank'],
    ['/llm-logs', '', ''],
  ]) {
    const anchor = document.createElement('a');
    anchor.href = href;
    if (download) anchor.download = download;
    if (target) anchor.target = target;
    document.body.append(anchor);
    const event = new MouseEvent('click', { bubbles: true, cancelable: true });
    document.body.addEventListener(
      'click',
      (e) => {
        expect(e.defaultPrevented).toBe(false);
        e.preventDefault();
      },
      { once: true },
    );
    anchor.dispatchEvent(event);
    anchor.remove();
  }
  router.stop();
});
it('shows the shared default only to providers that offer it', () => {
  const field = {
    key: 'mode',
    widget: 'select',
    default: 'b',
    enum: [{ value: 'a' }, { value: 'b', providers: ['x'] }],
  } as Parameters<typeof displayDefault>[0];
  expect(displayDefault(field, 'x')).toBe('b');
  expect(displayDefault(field, 'y')).toBe('a');
  expect(displayDefault({ key: 'n', widget: 'number', default: 3 } as typeof field, 'y')).toBe(3);
});

it('uses route depth to choose phone page transition direction', () => {
  const route = (path: string) => ({ path, pattern: path, name: path, params: {}, query: {} });
  expect(routeTransitionDirection(route('/model'), route('/model/providers'))).toBe('forward');
  expect(routeTransitionDirection(route('/model/providers/edit'), route('/model/providers'))).toBe(
    'backward',
  );
  expect(routeTransitionDirection(route('/model'), route('/voice'))).toBe('forward');
});
describe('Wi-Fi protocol', () => {
  it('requires a proxy URL, parses ordered BSS security and keeps stable network ordering', () => {
    expect(proxyChangeRequest({ enabled: true, url: '  ' })).toMatchObject({ ok: false });
    expect(
      proxyChangeRequest({ enabled: true, url: ' ', savedUrl: 'http://stored' }),
    ).toMatchObject({ ok: true, proxyUrl: 'http://stored' });
    expect(proxyChangeRequest({ enabled: false })).toMatchObject({ ok: true, proxyMode: 'system' });
    expect([
      ...parseSecuredSsids('BSS a\ncapability: ESS Privacy\nSSID: Locked\nBSS b\nSSID: Open'),
    ]).toEqual(['Locked']);
    expect(wifiSignalLevel({ signalPercent: 50 })).toBe(2);
    expect(wifiSignalLevel({ signalDbm: -80 })).toBe(1);
    expect(wifiSignalLevel({})).toBe(null);
    expect(
      currentNetworks(
        [
          { ssid: 'A', priority: 3 },
          { ssid: 'B', priority: 1 },
        ],
        'B',
      ).map((value) => value.ssid),
    ).toEqual(['B', 'A']);
    expect(
      otherNetworks(
        [
          { ssid: 'A', secured: true },
          { ssid: 'C', secured: false },
          { ssid: 'C', secured: false },
        ],
        ['A'],
        'B',
      ),
    ).toEqual([{ ssid: 'C', secured: false }]);
  });
});
it('groups split NDJSON records and preserves truncated diagnostics without rendering unsafe images', () => {
  const parser: LogParser = { groups: [], pendingGroup: null, buffer: '', invalidLines: 0 };
  processLogChunk(parser, '{"kind":"request","body":"{}"}\n{"kind":"res', false);
  processLogChunk(parser, 'ponse","body":"answer"}\nbad\n', true);
  expect(parser.groups).toHaveLength(1);
  expect(parser.groups[0].response?.body).toBe('answer');
  expect(parser.invalidLines).toBe(1);
  for (const url of [
    'javascript:alert(1)',
    'file:///etc/passwd',
    'data:text/html;base64,SGk=',
    'data:image/svg+xml;base64,PHN2Zz4=',
  ])
    expect(imageUrlFromPart({ image_url: url })).toBe('');
  expect(isValidLogFileName('../llm-http-a.log')).toBe(false);
  const ops = buildMessageDiffOps(
    [{ role: 'user', content: 'a' }],
    [
      { role: 'user', content: 'b' },
      { role: 'assistant', content: 'answer' },
    ],
  );
  expect(ops.map((value) => value.kind)).toEqual(['modified', 'added']);
  expect(buildLineDiffRows('a\nb', 'a\nc').map((value) => value.kind)).toEqual([
    'same',
    'del',
    'add',
  ]);
});

it('renews expired maintenance sessions using the same idempotency key', async () => {
  let sessions = 0,
    attempts = 0;
  const headers: Headers[] = [];
  vi.stubGlobal('fetch', async (path: string, options?: RequestInit) => {
    if (path === '/api/maintenance/sessions') {
      sessions++;
      return new Response(
        JSON.stringify({ expires_at: '2099-01-01', csrf_token: `csrf-${sessions}` }),
      );
    }
    headers.push(new Headers(options?.headers));
    attempts++;
    return new Response(
      JSON.stringify(attempts === 1 ? { error: 'maintenance_session_required' } : { ok: true }),
      { status: attempts === 1 ? 401 : 200 },
    );
  });
  await createBackupEngine(() => {}).capabilities();
  expect(sessions).toBe(2);
  expect(headers[0].get('X-Aico-Request-ID')).toBe(headers[1].get('X-Aico-Request-ID'));
  expect(headers.map((value) => value.get('X-Aico-CSRF-Token'))).toEqual(['csrf-1', 'csrf-2']);
});

function makeRestoreArchive() {
  const header = new TextEncoder().encode(
    JSON.stringify({ protection: { algorithm: 'sha256-chunked' } }),
  );
  const bytes = new Uint8Array(14 + header.length + 96);
  bytes.set(new TextEncoder().encode('AICOBKP1'));
  const view = new DataView(bytes.buffer);
  view.setUint16(8, 1);
  view.setUint32(10, header.length);
  bytes.set(header, 14);
  return new NodeBlob([bytes]) as unknown as File;
}

function maintenanceSession() {
  return new Response(JSON.stringify({ expires_at: '2099-01-01T00:00:00Z', csrf_token: 'csrf' }));
}

it('continues restore upload when a cancellation request fails', async () => {
  let releaseFirstChunk!: () => void;
  let signalFirstChunk!: () => void;
  const firstChunkStarted = new Promise<void>((resolve) => {
    signalFirstChunk = resolve;
  });
  const chunkPaths: string[] = [];
  vi.stubGlobal('fetch', async (path: string, options?: RequestInit) => {
    if (path === '/api/maintenance/sessions') return maintenanceSession();
    if (path === '/api/restore/jobs' && options?.method === 'POST')
      return new Response(
        JSON.stringify({ job_id: 'restore-1', state: 'restore_ingest', chunk_size: 32 }),
      );
    if (path.includes('/chunks/')) {
      chunkPaths.push(path);
      if (path.endsWith('/chunks/0')) {
        signalFirstChunk();
        await new Promise<void>((resolve) => {
          releaseFirstChunk = resolve;
        });
      }
      return new Response(
        JSON.stringify({ state: 'uploading_and_staging', received_bytes: chunkPaths.length * 32 }),
      );
    }
    if (path.endsWith('/restore-1') && options?.method === 'DELETE')
      throw new Error('device unavailable');
    if (path.endsWith('/validate'))
      return new Response(
        JSON.stringify({ job_id: 'restore-1', state: 'prepared', plan_digest: 'digest' }),
      );
    if (path.endsWith('/apply'))
      return new Response(JSON.stringify({ job_id: 'restore-1', state: 'completed' }));
    throw new Error(`unexpected request: ${path}`);
  });
  const engine = createBackupEngine(() => {});
  const selection = await engine.chooseRestore(makeRestoreArchive());
  const started = engine.startRestore({ confirmIdentity: false, selection: selection.id });
  await firstChunkStarted;
  await expect(engine.cancel()).rejects.toThrow('device unavailable');
  releaseFirstChunk();
  await started;
  expect(chunkPaths.length).toBeGreaterThan(1);
});

it('ignores old upload cleanup after cancellation and a new restore starts', async () => {
  let rejectOldChunk!: (error: Error) => void;
  let releaseCancel!: (response: Response) => void;
  let releaseCleanup!: (response: Response) => void;
  let releaseNewChunk!: (response: Response) => void;
  let created = 0;
  let chunks = 0;
  let deletes = 0;
  vi.stubGlobal('fetch', async (path: string, options?: RequestInit) => {
    if (path === '/api/maintenance/sessions') return maintenanceSession();
    if (path === '/api/restore/jobs' && options?.method === 'POST')
      return new Response(
        JSON.stringify({
          job_id: `restore-${++created}`,
          state: 'restore_ingest',
          chunk_size: 512,
        }),
      );
    if (path.includes('/chunks/')) {
      chunks++;
      return new Promise<Response>((resolve, reject) => {
        if (created === 1) rejectOldChunk = reject;
        else releaseNewChunk = resolve;
      });
    }
    if (options?.method === 'DELETE') {
      deletes++;
      return new Promise<Response>((resolve) => {
        if (deletes === 1) releaseCancel = resolve;
        else releaseCleanup = resolve;
      });
    }
    if (path.endsWith('/validate'))
      return new Response(JSON.stringify({ state: 'prepared', plan_digest: 'digest' }));
    if (path.endsWith('/apply')) return new Response(JSON.stringify({ state: 'completed' }));
    throw new Error(`unexpected request: ${path}`);
  });
  const changed = vi.fn();
  const engine = createBackupEngine(changed);
  const selection = await engine.chooseRestore(makeRestoreArchive());
  const options = { confirmIdentity: false, selection: selection.id };
  const oldRestore = engine.startRestore(options);
  await vi.waitFor(() => expect(chunks).toBe(1));
  const cancellation = engine.cancel();
  await vi.waitFor(() => expect(deletes).toBe(1));
  rejectOldChunk(new Error('old upload failed'));
  await vi.waitFor(() => expect(deletes).toBe(2));
  releaseCancel(new Response(JSON.stringify({ state: 'cancelled' })));
  await expect(cancellation).resolves.toBe(true);
  const nextRestore = engine.startRestore(options);
  await vi.waitFor(() => expect(chunks).toBe(2));
  releaseCleanup(new Response(JSON.stringify({ state: 'cancelled' })));
  await oldRestore;
  try {
    expect(changed).toHaveBeenLastCalledWith(
      expect.objectContaining({ running: true, error: false }),
    );
  } finally {
    releaseNewChunk(new Response(JSON.stringify({ state: 'uploading_and_staging' })));
    await nextRestore;
  }
});

it('reconciles a lost validate response against the prepared restore job', async () => {
  let validateCalls = 0;
  const requests: string[] = [];
  vi.stubGlobal('fetch', async (path: string, options?: RequestInit) => {
    requests.push(`${options?.method || 'GET'} ${path}`);
    if (path === '/api/maintenance/sessions') return maintenanceSession();
    if (path === '/api/restore/jobs' && options?.method === 'POST')
      return new Response(
        JSON.stringify({ job_id: 'restore-2', state: 'restore_ingest', chunk_size: 512 }),
      );
    if (path.includes('/chunks/'))
      return new Response(JSON.stringify({ state: 'uploading_and_staging', received_bytes: 128 }));
    if (path.endsWith('/validate')) {
      validateCalls++;
      throw new Error('connection lost after validate');
    }
    if (path === '/api/restore/jobs/restore-2')
      return new Response(
        JSON.stringify({ job_id: 'restore-2', state: 'prepared', plan_digest: 'digest' }),
      );
    if (path.endsWith('/apply'))
      return new Response(JSON.stringify({ job_id: 'restore-2', state: 'completed' }));
    throw new Error(`unexpected request: ${path}`);
  });
  const engine = createBackupEngine(() => {});
  const selection = await engine.chooseRestore(makeRestoreArchive());
  await engine.startRestore({ confirmIdentity: false, selection: selection.id });
  expect(validateCalls).toBe(1);
  expect(requests).toContain('POST /api/restore/jobs/restore-2/apply');
  expect(requests).not.toContain('DELETE /api/restore/jobs/restore-2');
});

it('allows reattachment after a stopped restore driver while suppressing active duplicates', async () => {
  vi.useFakeTimers();
  let statusCalls = 0;
  let applyCalls = 0;
  vi.stubGlobal('fetch', async (path: string, options?: RequestInit) => {
    if (path === '/api/maintenance/sessions') return maintenanceSession();
    if (path === '/api/maintenance/current')
      return new Response(
        JSON.stringify({
          job_id: 'restore-3',
          operation: 'restore',
          phase: 'validating',
          job: { job_id: 'restore-3', state: 'validating' },
        }),
      );
    if (path === '/api/restore/jobs/restore-3') {
      statusCalls++;
      if (statusCalls <= 5)
        return new Response(JSON.stringify({ error: 'offline' }), { status: 503 });
      return new Response(
        JSON.stringify({ job_id: 'restore-3', state: 'prepared', plan_digest: 'digest' }),
      );
    }
    if (path.endsWith('/apply')) {
      applyCalls++;
      return new Response(JSON.stringify({ job_id: 'restore-3', state: 'completed' }));
    }
    throw new Error(`unexpected request: ${options?.method || 'GET'} ${path}`);
  });
  const engine = createBackupEngine(() => {});
  await expect(engine.attach()).resolves.toBe(true);
  await expect(engine.attach()).resolves.toBe(false);
  await vi.advanceTimersByTimeAsync(5000);
  for (let index = 0; index < 12; index++) await Promise.resolve();
  await expect(engine.attach()).resolves.toBe(true);
  for (let index = 0; index < 12; index++) await Promise.resolve();
  expect(applyCalls).toBe(1);
  vi.useRealTimers();
});
