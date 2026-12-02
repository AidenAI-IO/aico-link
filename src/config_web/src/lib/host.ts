/**
 * Messages to the companion app hosting this page in a WebView.
 *
 * The app draws the navigation bar natively, so a page reports what that bar
 * should show — title, whether there is something to save, and what saving
 * will need — and the app sends `aico:save-request` back when its save
 * button is tapped. A standalone browser has no bridge and ignores all of it.
 *
 * Message types:
 *   - `aico_config_save_state` {title, dirty, disabled, apply, action_label};
 *     `title` and `action_label` arrive translated into the device's language
 *   - `aico_config_restart` {apply, phase: 'started' | 'finished' | 'failed'}
 *   - `aico_config_reset` — the board accepted a reset or reported one pending.
 *     The app should clear local onboarding and reopen setup. Board cleanup may
 *     still be pending.
 *   - `aico_connection_state` {connected}; the page's aggregate host,
 *     transport, and heartbeat connectivity
 */

/**
 * @param {object} message
 * @param {Window} [win] - injectable for tests.
 */
export function postToHost(
  message: Record<string, unknown>,
  win = typeof window === 'undefined' ? null : window,
) {
  try {
    if (!win?.ReactNativeWebView) return false;
    win.ReactNativeWebView.postMessage(JSON.stringify(message));
    return true;
  } catch {
    // A host that rejects the message must not break the page.

    return false;
  }
}
