/* Exercise the real failure counter and BSSID list without an event loop. */
#include "includes.h"
#include "common.h"
#include "config.h"
#include "wpa_supplicant_i.h"
#include "bss.h"
#include "bssid_ignore.h"
#include "eloop.h"
#include <assert.h>

static int delay_ms;

void wpa_supplicant_req_scan(struct wpa_supplicant *w, int sec, int usec)
{
    delay_ms = sec * 1000 + usec / 1000;
}

int eloop_cancel_timeout(eloop_timeout_handler handler, void *eloop, void *ctx)
{
    return 0;
}

int eloop_register_timeout(unsigned int sec, unsigned int usec,
                           eloop_timeout_handler handler, void *eloop, void *ctx)
{
    abort();
}

static void check_loss(enum wpa_states state, int filter, int pinned,
                       int has_peer, unsigned int expected)
{
    struct wpa_ssid ssid = {
        .ssid = (u8 *) "x", .ssid_len = 1, .bssid_set = pinned
    };
    struct wpa_config conf = { .ignore_old_scan_res = filter, .ssid = &ssid };
    struct wpa_bss cur = {
        .bssid = { 2, 1 }, .ssid = { 'x' }, .ssid_len = 1, .freq = 5180
    };
    struct wpa_bss peer = {
        .bssid = { 2, 2 }, .ssid = { 'x' }, .ssid_len = 1, .freq = 5180
    };
    struct wpa_supplicant w = {
        .conf = &conf, .current_ssid = &ssid, .current_bss = &cur,
        .wpa_state = state, .assoc_freq = cur.freq
    };
    dl_list_init(&w.bss);
    dl_list_add(&w.bss, &cur.list);
    if (has_peer)
        dl_list_add(&w.bss, &peer.list);

    delay_ms = -1;
    wpas_connection_failed(&w, cur.bssid);
    assert(w.consecutive_conn_failures == expected && delay_ms == 100);
    assert(!ssid.disabled_until.sec);
    assert(!!w.link_loss.remaining ==
           (state == WPA_COMPLETED && filter && !pinned));
    assert(w.link_loss.freq ==
           (w.link_loss.remaining && !has_peer ? cur.freq : 0));
    if (!expected) {
        assert(wpa_bssid_ignore_is_listed(&w, cur.bssid));
        assert(w.next_scan_freqs && *w.next_scan_freqs == peer.freq);

        /* The fourth failed attempt must still trigger the profile hold. */
        w.wpa_state = WPA_ASSOCIATING;
        for (unsigned int count = 1; count <= 4; count++) {
            wpas_connection_failed(&w, peer.bssid);
            assert(w.consecutive_conn_failures == count);
            assert(!!ssid.disabled_until.sec == (count == 4));
        }
    }
    wpa_bssid_ignore_clear(&w);
    os_free(w.next_scan_freqs);
}

int main(void)
{
    check_loss(WPA_COMPLETED, 1, 0, 1, 0);
    check_loss(WPA_COMPLETED, 0, 0, 1, 1);
    check_loss(WPA_COMPLETED, 1, 1, 1, 1);
    check_loss(WPA_COMPLETED, 1, 0, 0, 1);
    check_loss(WPA_COMPLETED, 0, 0, 0, 1);
    check_loss(WPA_COMPLETED, 1, 1, 0, 1);
    check_loss(WPA_4WAY_HANDSHAKE, 1, 0, 0, 1);
    check_loss(WPA_4WAY_HANDSHAKE, 1, 0, 1, 1);
    return 0;
}
