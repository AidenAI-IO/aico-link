import { REQUEST_TIMEOUT, STATUS_REQUEST_TIMEOUT } from '../api/client';
import { t } from './i18n';

/**
 * Config Web relays some requests to the Agent (speaker, memory, config
 * reload) and reports a failed hop as `agent <what> request failed: <Go error>`.
 * When the Agent is simply not listening (stopped, starting or restarting),
 * that Go error is a socket diagnostic the user cannot act on.
 */
const AGENT_UNREACHABLE =
  /^agent [\w -]+ request failed: .*(?:connection refused|connection reset|no such file or directory|EOF$)/;

/** Translate known transport errors at display time, keeping server diagnostics intact. */
export function requestErrorText(message: string) {
  if (AGENT_UNREACHABLE.test(message)) return t('ui.agent_unreachable');
  switch (message) {
    case STATUS_REQUEST_TIMEOUT:
    case REQUEST_TIMEOUT:
      return t('ui.request_timeout');
    case 'Failed to fetch':
    case 'Load failed':
      return t('ui.network_error');
    case 'Wi-Fi connection task timed out':
      return t('wifi.connection_timeout');
    default:
      return message;
  }
}
