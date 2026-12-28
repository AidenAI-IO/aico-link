import { File as NodeFile } from 'node:buffer';

export function makeRestoreArchive() {
  const header = new TextEncoder().encode(
    JSON.stringify({ protection: { algorithm: 'sha256-chunked' } }),
  );
  const bytes = new Uint8Array(14 + header.length + 96);
  bytes.set(new TextEncoder().encode('AICOBKP1'));
  const view = new DataView(bytes.buffer);
  view.setUint16(8, 1);
  view.setUint32(10, header.length);
  bytes.set(header, 14);
  return new NodeFile([bytes], 'test.aico-backup') as unknown as File;
}

export function maintenanceSession() {
  return new Response(JSON.stringify({ expires_at: '2099-01-01T00:00:00Z', csrf_token: 'csrf' }));
}
