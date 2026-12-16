import { REQUEST_TIMEOUT, STATUS_REQUEST_TIMEOUT } from '../api/client';
import { t } from './i18n';

/** Translate known transport errors at display time, keeping server diagnostics intact. */
export function requestErrorText(message: string) {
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
