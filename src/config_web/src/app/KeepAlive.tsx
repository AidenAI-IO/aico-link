import { useQuery } from '../hooks/query';

// The connection guard probes Config Web itself. Renew the Agent's sleep
// timer independently so an Agent restart cannot trip the connection guard.
export function KeepAlive() {
  useQuery((signal) => fetch('/api/keepalive', { method: 'POST', signal }), [], 15000);
  return null;
}
