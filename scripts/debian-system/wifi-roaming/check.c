/* Build against the patched Debian source, with no actual radio. */
#include "bgscan_simple.c"
#include "events.c"
#include "scan.c"
#include <assert.h>

static void check_channels(void)
{
    struct wpa_ssid ssid = { .ssid = (u8 *) "x", .ssid_len = 1 };
    struct wpa_config conf = { 0 };
    struct wpa_supplicant w = {
        .conf = &conf, .assoc_freq = 5180, .current_ssid = &ssid,
        .wpa_state = WPA_COMPLETED
    };
    struct bgscan_simple_data d = {
        .wpa_s = &w, .ssid = &ssid, .last_full = 100, .scan_interval = 30
    };
    struct os_reltime now = { .sec = 120 };
    struct wpa_bss peer = { .ssid = { 'x' }, .ssid_len = 1, .freq = 2447,
                            .last_update = { .sec = 115 } };
    int freqs[3] = {0};
    dl_list_init(&w.bss);
    assert(bgscan_simple_get_params(&d, "30:-70:3600") == 0);
    assert(!bgscan_simple_hints(&d, freqs, 3, &now));
    assert(!bgscan_simple_fade(&d, 0, -86, &now));
    assert(bgscan_simple_next(&d, &now) == 30);
    assert(bgscan_simple_get_params(&d, "30:-70:3600:5") == 0);
    assert(bgscan_simple_next(&d, &now) == 5);
    assert(!bgscan_simple_fade(&d, 1, -86, &now));
    assert(!bgscan_simple_fade(&d, 0, -84, &now));
    assert(bgscan_simple_fade(&d, 0, -86, &now));
    assert(bgscan_simple_next(&d, &now) == 1);
    assert(bgscan_simple_hints(&d, freqs, 3, &now));
    assert(freqs[0] == 5180 && freqs[1] == 0);
    dl_list_add(&w.bss, &peer.list);
    assert(bgscan_simple_hints(&d, freqs, 3, &now));
    assert(freqs[1] == 2447 && freqs[2] == 0);
    assert(!bgscan_simple_hints(&d, freqs, 2, &now));
    peer.freq = w.assoc_freq;
    assert(bgscan_simple_hints(&d, freqs, 2, &now) && !freqs[1]);
    peer.freq = 2447;
    peer.ssid[0] = 'y';
    assert(bgscan_simple_hints(&d, freqs, 3, &now) && !freqs[1]);
    peer.ssid[0] = 'x';
    peer.last_update.sec = 58;
    assert(bgscan_simple_hints(&d, freqs, 3, &now) && !freqs[1]);
    conf.passive_scan = 1;
    assert(!bgscan_simple_hints(&d, freqs, 3, &now));
    conf.passive_scan = 0;
    ssid.scan_freq = freqs;
    assert(!bgscan_simple_hints(&d, freqs, 3, &now));
    ssid.scan_freq = NULL;
    now.sec = 123;
    assert(!bgscan_simple_fade(&d, 0, -89, &now));
    assert(bgscan_simple_next(&d, &now) == 1);
    now.sec = 125;
    assert(bgscan_simple_next(&d, &now) == 5);
    now.sec = 128;
    assert(bgscan_simple_next(&d, &now) == 2);
    now.sec = 130;
    assert(!bgscan_simple_hints(&d, freqs, 3, &now));
    now.sec = 136;
    assert(bgscan_simple_fade(&d, 0, -85, &now));
    assert(!bgscan_simple_hints(&d, freqs, 3, &now));
    assert(bgscan_simple_get_params(&d, "30:-70:3600:1") < 0);
    assert(bgscan_simple_get_params(&d, "30:-70:3600:30") < 0);
}

static void check_traffic(void)
{
    struct wpa_ssid ssid = { .ssid = (u8 *) "x", .ssid_len = 1 };
    struct wpa_supplicant w = {
        .wpa_state = WPA_COMPLETED, .current_ssid = &ssid,
        .scan_interval = 5, .own_scan_running = 1
    };
    struct bgscan_simple_data d = {
        .short_interval = 30, .last_full = 100, .hint_interval = 3,
        .scan_interval = 30, .wpa_s = &w, .ssid = &ssid
    };
    struct os_reltime now = { .sec = 102 };
    struct hostap_sta_driver_data sta = {
        .rx_packets = 100, .tx_packets = 50, .signal = -86
    };
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    /* Idle time and sporadic outgoing packets cannot start a survey. */
    now.usec = 500000;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    now.sec++;
    sta.tx_packets++;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    now.sec++;
    sta.tx_packets += 5;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    now.sec++;
    sta.tx_packets += 5;
    sta.rx_packets++;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    /* A recent RX only suppresses a redundant retry for an empty survey. */
    assert(!bgscan_simple_empty_survey(&d, &now));
    d.narrow_pending = 1;
    assert(bgscan_simple_empty_survey(&d, &now));
    /* Direct background surveys may inherit the initial scan type. */
    w.last_scan_req = INITIAL_SCAN_REQ;
    assert(bgscan_simple_empty_survey(&d, &now));
    w.last_scan_res_used = 1;
    assert(!bgscan_simple_empty_survey(&d, &now));
    w.last_scan_res_used = 0;
    w.last_scan_req = MANUAL_SCAN_REQ;
    assert(!bgscan_simple_empty_survey(&d, &now));
    w.last_scan_req = NORMAL_SCAN_REQ;
    w.reassociate = 1;
    assert(!bgscan_simple_empty_survey(&d, &now));
    w.reassociate = 0;
    w.wpa_state = WPA_SCANNING;
    assert(!bgscan_simple_empty_survey(&d, &now));
    w.wpa_state = WPA_COMPLETED;

    for (int i = 0; i < 7; i++) {
        now.usec = now.usec ? 0 : 500000;
        if (!now.usec)
            now.sec++;
        sta.tx_packets += 3;
        assert(bgscan_simple_stalled(&d, &sta, &now) == (i == 1 || i == 4));
        if (i == 1) {
            d.traffic.burst = now;
            d.traffic.followup = 1;
        }
        if (i == 4)
            d.traffic.followup = 0;
    }

    assert(!bgscan_simple_empty_survey(&d, &now));
    /* A delayed poll, strong signal and counter reset break the streak. */
    now.sec += 10;
    sta.tx_packets += 30;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    now.sec++;
    sta.tx_packets += 4;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    now.sec++;
    sta.tx_packets = 2;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    now.sec++;
    sta.tx_packets += 4;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
    now.sec++;
    sta.tx_packets += 4;
    sta.signal = -70;
    assert(!bgscan_simple_stalled(&d, &sta, &now));
}

static int poll_current(void *ctx, struct wpa_signal_info *info)
{
    *info = (struct wpa_signal_info) { .frequency = 5180, .current_signal = -87 };
    return 0;
}

static void next_survey(struct wpa_supplicant *w, struct wpa_bss *peer,
                        int seconds)
{
    w->scan_trigger_time.sec += seconds;
    w->current_bss->last_update = peer->last_update = w->scan_trigger_time;
    w->current_bss->last_update_idx = peer->last_update_idx = ++w->bss_update_idx;
}

static void check_candidates(void)
{
    struct wpa_ssid ssid = { .ssid = (u8 *) "x", .ssid_len = 1 };
    struct wpa_config conf = { .ap_scan = 1 };
    struct wpa_driver_ops ops = { .signal_poll = poll_current };
    struct wpa_bss cur = {
        .id = 1, .bssid = { 2, 1 }, .ssid = { 'x' }, .ssid_len = 1, .freq = 5180,
        .flags = WPA_BSS_LEVEL_DBM, .last_update = { .sec = 100 },
        .last_update_idx = 2, .level = -88
    };
    struct wpa_bss peer = {
        .id = 2, .bssid = { 2, 2 }, .ssid = { 'x' }, .ssid_len = 1, .freq = 5180,
        .flags = WPA_BSS_LEVEL_DBM, .last_update = { .sec = 100 },
        .last_update_idx = 2, .level = -85
    };
    struct wpa_supplicant w = {
        .conf = &conf, .driver = &ops, .current_ssid = &ssid,
        .current_bss = &cur, .bssid = { 2, 1 }, .wpa_state = WPA_COMPLETED,
        .scan_trigger_time = { .sec = 100 }, .bss_update_idx = 2
    };
    dl_list_init(&w.bss);
    dl_list_add(&w.bss, &cur.list);
    assert(skip_roam_candidate(&w, &ssid, &peer));
    assert(!skip_roam_candidate(&w, &ssid, &cur));
    w.reassociate = 1;
    assert(!skip_roam_candidate(&w, &ssid, &peer));
    w.reassociate = 0;
    cur.level = -84;
    peer.level = -78;
    assert(!skip_roam_candidate(&w, &ssid, &peer));
    assert(wpa_supplicant_need_to_roam(&w, &peer, &ssid));
    peer.last_update.sec = 90;
    assert(skip_roam_candidate(&w, &ssid, &peer));

    /* One missed survey with a marginal alternative, then a second miss. */
    cur.level = -89;
    peer.level = -88;
    peer.last_update.sec = w.scan_trigger_time.sec = 105;
    peer.last_update_idx = ++w.bss_update_idx;
    assert(!wpa_supplicant_need_to_roam(&w, &peer, &ssid));
    peer.level = -77;
    assert(wpa_supplicant_need_to_roam(&w, &peer, &ssid));
    peer.level = -88;
    peer.last_update_idx = ++w.bss_update_idx;
    assert(wpa_supplicant_need_to_roam(&w, &peer, &ssid));

    /* Two rapid misses with a much worse target, then an escape. */
    cur.last_update.sec = 102;
    peer.level = -91;
    assert(!wpa_supplicant_need_to_roam(&w, &peer, &ssid));
    peer.level = -86;
    assert(wpa_supplicant_need_to_roam(&w, &peer, &ssid));
    peer.level = -91;
    peer.last_update_idx = ++w.bss_update_idx;
    assert(wpa_supplicant_need_to_roam(&w, &peer, &ssid));

    /* A single weak gain must persist across distinct, adjacent surveys. */
    cur.level = -85;
    peer.level = -80;
    struct wpa_bss third = peer;
    third.id = 3;
    third.bssid[1] = 3;
    third.level = -81;
    next_survey(&w, &peer, 3);
    assert(skip_roam_candidate(&w, &ssid, &peer));
    assert(skip_roam_candidate(&w, &ssid, &peer));
    third.last_update = peer.last_update;
    third.last_update_idx = peer.last_update_idx;
    assert(skip_roam_candidate(&w, &ssid, &third));
    next_survey(&w, &peer, 3);
    assert(!skip_roam_candidate(&w, &ssid, &peer));
    peer.id = 4;
    assert(skip_roam_candidate(&w, &ssid, &peer));
    next_survey(&w, &peer, 9);
    assert(skip_roam_candidate(&w, &ssid, &peer));
    next_survey(&w, &peer, 3);
    next_survey(&w, &peer, 3);
    assert(skip_roam_candidate(&w, &ssid, &peer));
    peer.level = -79;
    assert(!skip_roam_candidate(&w, &ssid, &peer));
}

static void check_retry(void)
{
    struct wpa_ssid held = { .disabled_until = { .sec = 110 } };
    struct wpa_ssid other = { .next = &held };
    struct wpa_config conf = { .ssid = &other };
    struct wpa_supplicant w = {
        .conf = &conf, .wpa_state = WPA_SCANNING, .consecutive_conn_failures = 4
    };
    assert(retry_at_profile_resume(&w, 4, 103) == 4);
    assert(retry_at_profile_resume(&w, 4, 109) == 1);
    assert(held.disabled_until.sec == 110);
    held.disabled = 1;
    assert(retry_at_profile_resume(&w, 4, 109) == 4);
    held.disabled = 0;
    w.disconnected = 1;
    assert(retry_at_profile_resume(&w, 4, 109) == 4);
}

static void check_last_channel(void)
{
    struct wpa_ssid ssid = { .id = 7 };
    struct wpa_config conf = { .ssid = &ssid, .ignore_old_scan_res = 1 };
    struct wpa_supplicant w = {
        .conf = &conf, .last_ssid = &ssid, .wpa_state = WPA_SCANNING,
        .last_scan_req = NORMAL_SCAN_REQ, .scan_prev_wpa_state = WPA_DISCONNECTED
    };
    struct wpa_driver_scan_params params = { 0 };
    struct os_reltime now;
    int restricted[] = { 2412, 0 };
    assert(os_get_reltime(&now) == 0);
    w.link_loss.profile_id = ssid.id;
    w.link_loss.until = now.sec + 12;
    w.link_loss.remaining = 4;
    w.link_loss.freq = 5200;
    wpas_scan_last_channel(&w, &params);
    assert(params.freqs && params.freqs[0] == 5200 && !params.freqs[1]);
    os_free(params.freqs);
    params.freqs = NULL;
    /* A miss goes directly to normal coverage and preserves the retry budget. */
    assert(retry_after_link_loss(&w, 5, now.sec) == 0);
    assert(w.link_loss.remaining == 4);
    wpas_scan_last_channel(&w, &params);
    assert(!params.freqs && retry_after_link_loss(&w, 5, now.sec) == 1);

    /* Other requests consume the hint without inheriting the restriction. */
    w.link_loss.freq = 5200;
    w.last_scan_req = MANUAL_SCAN_REQ;
    wpas_scan_last_channel(&w, &params);
    assert(!params.freqs);
    w.last_scan_req = NORMAL_SCAN_REQ;
    wpas_scan_last_channel(&w, &params);
    assert(!params.freqs);
    w.link_loss.freq = 5200;
    params.freqs = restricted;
    wpas_scan_last_channel(&w, &params);
    assert(params.freqs == restricted && !w.link_loss.single_channel);
    params.freqs = NULL;
    w.link_loss.freq = 5200;
    ssid.scan_freq = restricted;
    wpas_scan_last_channel(&w, &params);
    assert(!params.freqs);

    /* Leave other enabled networks eligible on their own channels. */
    struct wpa_ssid other = { .id = 8 };
    ssid.scan_freq = NULL;
    ssid.next = &other;
    w.link_loss.freq = 5200;
    wpas_scan_last_channel(&w, &params);
    assert(!params.freqs);
    other.disabled = 1;
    w.link_loss.freq = 5200;
    wpas_scan_last_channel(&w, &params);
    assert(params.freqs && params.freqs[0] == 5200);
    os_free(params.freqs);
}

static void check_link_loss(void)
{
    struct wpa_ssid ssid = { .id = 7 };
    struct wpa_config conf = { .ssid = &ssid, .ignore_old_scan_res = 1 };
    struct wpa_supplicant w = {
        .conf = &conf, .last_ssid = &ssid, .wpa_state = WPA_SCANNING,
        .consecutive_conn_failures = 1, .last_scan_req = NORMAL_SCAN_REQ
    };
    assert(retry_after_link_loss(&w, 5, 100) == 5);
    w.link_loss.profile_id = ssid.id;
    w.link_loss.until = 112;
    w.link_loss.remaining = 4;
    ssid.disabled_until.sec = 105;
    assert(retry_after_link_loss(&w, 5, 102) == 5);
    ssid.disabled_until.sec = 0;
    w.disconnected = 1;
    assert(retry_after_link_loss(&w, 5, 102) == 5);
    w.disconnected = 0;
    w.wpa_state = WPA_COMPLETED;
    assert(retry_after_link_loss(&w, 5, 102) == 5);
    w.wpa_state = WPA_SCANNING;
    w.last_scan_req = MANUAL_SCAN_REQ;
    assert(retry_after_link_loss(&w, 5, 102) == 5);
    w.last_scan_req = NORMAL_SCAN_REQ;
    w.consecutive_conn_failures = 4;
    assert(retry_after_link_loss(&w, 5, 102) == 5);
    w.consecutive_conn_failures = 2;
    w.last_ssid = NULL;
    assert(retry_after_link_loss(&w, 5, 102) == 5);
    w.last_ssid = &ssid;
    for (int now = 102; now <= 108; now += 2)
        assert(retry_after_link_loss(&w, 5, now) == 1);
    assert(retry_after_link_loss(&w, 5, 110) == 5);
    w.link_loss.remaining = 1;
    assert(retry_after_link_loss(&w, 5, 112) == 5);
}

static void check_assoc_width(void)
{
    struct os_reltime now = { .sec = 100 };
    struct wpa_bss target = {
        .freq = 5745, .flags = WPA_BSS_LEVEL_DBM, .level = -77,
        .last_update = { .sec = 95 }
    };

    assert(!wpa_bss_use_20mhz(NULL, -77, 0, &now));
    assert(!wpa_bss_use_20mhz(&target, 0, 0, &now));
    assert(wpa_bss_use_20mhz(&target, -77, 0, &now));
    assert(!wpa_bss_use_20mhz(&target, -77, 1, &now));
    /* A new reading or threshold takes effect without a hold period. */
    target.level = -76;
    assert(!wpa_bss_use_20mhz(&target, -77, 0, &now));
    assert(wpa_bss_use_20mhz(&target, -75, 0, &now));
    now.usec = 1;
    assert(!wpa_bss_use_20mhz(&target, -75, 0, &now));

    static const struct {
        int freq, level, flags, missed, age, narrow;
    } cases[] = {
        { 5200, -85, WPA_BSS_LEVEL_DBM, 0, 1, 1 },
        { 2437, -85, WPA_BSS_LEVEL_DBM, 0, 1, 0 },
        { 5955, -85, WPA_BSS_LEVEL_DBM, 0, 1, 0 },
        { 5200, -85, 0, 0, 1, 0 },
        { 5200, -85, WPA_BSS_LEVEL_DBM | WPA_BSS_LEVEL_INVALID, 0, 1, 0 },
        { 5200, -85, WPA_BSS_LEVEL_DBM, 1, 1, 0 },
        { 5200, -85, WPA_BSS_LEVEL_DBM, 0, -1, 0 },
        { 5200, -127, WPA_BSS_LEVEL_DBM, 0, 1, 0 },
    };
    for (size_t i = 0; i < ARRAY_SIZE(cases); i++) {
        struct wpa_bss bss = {
            .freq = cases[i].freq, .level = cases[i].level,
            .flags = cases[i].flags, .scan_miss_count = cases[i].missed,
            .last_update = { .sec = now.sec - cases[i].age }
        };
        assert(wpa_bss_use_20mhz(&bss, -80, 0, &now) == cases[i].narrow);
    }
}

static void check_width_hint(void)
{
    struct os_reltime now = { .sec = 100 };
    struct wpa_ssid ssid = { .id = 3 };
    struct wpa_bss bss = {
        .id = 8, .freq = 5180, .flags = WPA_BSS_LEVEL_DBM, .level = -76,
        .last_update = now
    };
    struct wpa_config conf = { 0 };
    struct wpa_supplicant w = {
        .conf = &conf, .current_ssid = &ssid, .current_bss = &bss,
        .wpa_state = WPA_COMPLETED, .assoc_freq = bss.freq
    };
    char cmd[80] = " ", reply[80];

    dl_list_init(&w.bss);
    dl_list_add(&w.bss, &bss.list);
    assert(!wpas_width_select(&w, &ssid, &bss, &now));
    w.width.started = now;
    assert(wpas_width_hint(&w, "", cmd + 1, sizeof(cmd) - 1, &now) > 0);
    now.sec += 23;
    assert(wpas_width_hint(&w, "", reply, sizeof(reply), &now) < 0);
    assert(wpas_width_hint(&w, " CHECK", reply, sizeof(reply), &now) > 0);
    assert(!strcmp(cmd + 1, reply));
    w.width.serial++;
    assert(wpas_width_hint(&w, cmd, reply, sizeof(reply), &now) < 0);
    w.width.serial--;
    now.sec += 3;
    assert(wpas_width_hint(&w, " CHECK", reply, sizeof(reply), &now) < 0);
    assert(wpas_width_hint(&w, cmd, reply, sizeof(reply), &now) < 0);

    for (unsigned int i = 0; i < 8; i++) {
        bss.last_update = now;
        assert(!wpas_width_select(&w, &ssid, &bss, &now));
        w.width.started = now;
        assert(wpas_width_hint(&w, "", cmd + 1, sizeof(cmd) - 1, &now) > 0);
        assert(wpas_width_hint(&w, cmd, reply, sizeof(reply), &now) > 0);
        assert(wpas_width_hint(&w, cmd, reply, sizeof(reply), &now) < 0);
        switch (i) {
        case 0: bss.level += 5; break;
        case 1: bss.level -= 6; break;
        case 2: ssid.id++; break;
        case 3: bss.freq = 5220; break;
        case 4: now.sec += 300; break;
        case 5: w.consecutive_conn_failures = 1; break;
        case 6: ssid.disable_ht40 = 1; break;
        case 7: assert(wpas_width_hint(&w, " CLEAR", reply, sizeof(reply), &now) > 0);
        }
        bss.last_update = now;
        assert(wpas_width_select(&w, &ssid, &bss, &now) == (i == 0));
        w.consecutive_conn_failures = 0;
        ssid.disable_ht40 = 0;
        w.assoc_freq = bss.freq;
        assert(!wpas_width_select(&w, &ssid, &bss, &now));
    }
    conf.assoc_20mhz_rssi = -70;
    assert(wpas_width_select(&w, &ssid, &bss, &now));
    assert(wpas_width_hint(&w, "", reply, sizeof(reply), &now) < 0);
}

int main(void)
{
    check_width_hint();
    check_assoc_width();
    check_channels();
    check_traffic();
    check_candidates();
    check_retry();
    check_last_channel();
    check_link_loss();
    return 0;
}
