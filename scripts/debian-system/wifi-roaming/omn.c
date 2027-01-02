/* Standalone, opt-in D80 downlink width experiment. No driver or profile changes. */
#define _POSIX_C_SOURCE 200809L
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <signal.h>
#include <sys/time.h>
#include <time.h>
#include <poll.h>
#include <net/if.h>
#include <linux/nl80211.h>
#include <netlink/genl/genl.h>
#include <netlink/genl/ctrl.h>
#include "omn-policy.h"

#define NETDEV "/sys/class/net/wlan0/"
#define PERIOD_MS 250

struct station {
    unsigned int index, generation, freq;
    uint8_t mac[6], ap[6];
    bool supported;
    int signal;
};

struct radio {
    struct nl_sock *cmd;
    int family, group;
    struct station sta;
    bool done, submitted;
    uint64_t cookie;
    int ack;
};

static volatile sig_atomic_t stopping;

static void stop(int signo)
{
    (void)signo;
    stopping = 1;
}

static int64_t clock_ms(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

static bool number(const char *path, unsigned int *value)
{
    FILE *f = fopen(path, "r");
    if (!f)
        return false;
    char buf[32], *end;
    bool ok = false;
    if (fgets(buf, sizeof(buf), f)) {
        unsigned long parsed = strtoul(buf, &end, 0);
        ok = end != buf && (*end == '\n' || *end == '\0') && parsed <= UINT32_MAX;
        if (ok)
            *value = (unsigned int)parsed;
    }
    fclose(f);
    return ok;
}

static bool d80(void)
{
    unsigned int vendor, device;
    return number(NETDEV "device/vendor", &vendor) && vendor == 0xc8a1 &&
           number(NETDEV "device/device", &device) && device == 0x0082;
}

static bool capable(struct nlattr *ie)
{
    return ie && supports_omn(nla_data(ie), nla_len(ie));
}

static void current_ap(struct station *s, struct nlattr *bss)
{
    struct nlattr *b[NL80211_BSS_MAX + 1];
    if (nla_parse_nested(b, NL80211_BSS_MAX, bss, NULL) < 0 ||
        !b[NL80211_BSS_STATUS] ||
        nla_get_u32(b[NL80211_BSS_STATUS]) != NL80211_BSS_STATUS_ASSOCIATED ||
        !b[NL80211_BSS_FREQUENCY] || nla_get_u32(b[NL80211_BSS_FREQUENCY]) != s->freq ||
        !b[NL80211_BSS_BSSID] || nla_len(b[NL80211_BSS_BSSID]) != 6)
        return;
    memcpy(s->ap, nla_data(b[NL80211_BSS_BSSID]), 6);
    s->supported = capable(b[NL80211_BSS_INFORMATION_ELEMENTS]) ||
                   capable(b[NL80211_BSS_BEACON_IES]);
}

static int receive(struct nl_msg *msg, void *ctx)
{
    struct radio *r = ctx;
    struct station *s = &r->sta;
    struct nlattr *v[NL80211_ATTR_MAX + 1];
    struct nlmsghdr *h = nlmsg_hdr(msg);
    if (h->nlmsg_type != r->family || genlmsg_parse(h, 0, v, NL80211_ATTR_MAX, NULL) < 0)
        return NL_SKIP;
    int cmd = ((struct genlmsghdr *)nlmsg_data(h))->cmd;
    if (cmd == NL80211_CMD_FRAME && v[NL80211_ATTR_COOKIE]) {
        r->submitted = true;
        r->cookie = nla_get_u64(v[NL80211_ATTR_COOKIE]);
        return NL_OK;
    }
    if (!v[NL80211_ATTR_IFINDEX] || nla_get_u32(v[NL80211_ATTR_IFINDEX]) != s->index)
        return NL_SKIP;

    switch (cmd) {
    case NL80211_CMD_NEW_INTERFACE:
        if (v[NL80211_ATTR_IFTYPE] &&
            nla_get_u32(v[NL80211_ATTR_IFTYPE]) == NL80211_IFTYPE_STATION &&
            v[NL80211_ATTR_MAC] && nla_len(v[NL80211_ATTR_MAC]) == 6 &&
            v[NL80211_ATTR_WIPHY_FREQ] && v[NL80211_ATTR_CHANNEL_WIDTH] &&
            nla_get_u32(v[NL80211_ATTR_CHANNEL_WIDTH]) == NL80211_CHAN_WIDTH_80) {
            s->freq = nla_get_u32(v[NL80211_ATTR_WIPHY_FREQ]);
            memcpy(s->mac, nla_data(v[NL80211_ATTR_MAC]), 6);
        }
        break;
    case NL80211_CMD_NEW_SCAN_RESULTS:
        if (v[NL80211_ATTR_BSS])
            current_ap(s, v[NL80211_ATTR_BSS]);
        break;
    case NL80211_CMD_NEW_STATION:
        if (v[NL80211_ATTR_STA_INFO] && v[NL80211_ATTR_MAC] &&
            nla_len(v[NL80211_ATTR_MAC]) == 6 &&
            !memcmp(s->ap, nla_data(v[NL80211_ATTR_MAC]), 6)) {
            struct nlattr *info[NL80211_STA_INFO_MAX + 1];
            if (!nla_parse_nested(info, NL80211_STA_INFO_MAX, v[NL80211_ATTR_STA_INFO], NULL)
                && info[NL80211_STA_INFO_SIGNAL])
                s->signal = (int8_t)nla_get_u8(info[NL80211_STA_INFO_SIGNAL]);
        }
        break;
    case NL80211_CMD_FRAME_TX_STATUS:
        if (r->submitted && v[NL80211_ATTR_COOKIE] &&
            nla_get_u64(v[NL80211_ATTR_COOKIE]) == r->cookie)
            r->ack = v[NL80211_ATTR_ACK] ? 1 : -1;
        break;
    }
    return NL_OK;
}

static int complete(struct nl_msg *msg, void *ctx)
{
    (void)msg;
    ((struct radio *)ctx)->done = true;
    return NL_STOP;
}

static bool read_until(struct nl_sock *sk, int64_t deadline)
{
    struct pollfd fd = { .fd = nl_socket_get_fd(sk), .events = POLLIN };
    /* Finish an outstanding request even when a shutdown signal arrives.
     * Its reply must not be mistaken for the restore request's reply. */
    for (;;) {
        int64_t left = deadline - clock_ms();
        if (left <= 0)
            return false;
        int ready = poll(&fd, 1, (int)left);
        if (ready < 0 && errno == EINTR)
            continue;
        return ready == 1 && (fd.revents & POLLIN) && nl_recvmsgs_default(sk) >= 0;
    }
}

static bool request(struct radio *r, int cmd, int width)
{
    struct station *s = &r->sta;
    struct nl_msg *m = nlmsg_alloc();
    bool ok = false;
    if (!m)
        return false;
    int flags = cmd == NL80211_CMD_GET_SCAN ? NLM_F_DUMP : 0;
    if (!genlmsg_put(m, NL_AUTO_PORT, NL_AUTO_SEQ, r->family, 0, flags, cmd, 0) ||
        nla_put_u32(m, NL80211_ATTR_IFINDEX, s->index))
        goto out;
    if (cmd == NL80211_CMD_GET_STATION && nla_put(m, NL80211_ATTR_MAC, 6, s->ap))
        goto out;
    if (cmd == NL80211_CMD_FRAME) {
        uint8_t frame[27];
        if (!s->supported || !build_omn(frame, s->ap, s->mac, width) ||
            nla_put(m, NL80211_ATTR_FRAME, sizeof(frame), frame))
            goto out;
    }
    r->done = false;
    if (nl_send_auto(r->cmd, m) < 0)
        goto out;
    int64_t deadline = clock_ms() + 1000;
    while (!r->done) {
        if (!read_until(r->cmd, deadline))
            goto out;
    }
    ok = true;
out:
    nlmsg_free(m);
    return ok;
}

static bool open_radio(struct radio *r)
{
    r->cmd = nl_socket_alloc();
    if (!r->cmd || genl_connect(r->cmd) < 0)
        return false;
    /* Bound the blocking receive inside a multipart scan-cache dump. */
    struct timeval timeout = { .tv_sec = 1 };
    if (setsockopt(nl_socket_get_fd(r->cmd), SOL_SOCKET, SO_RCVTIMEO,
                   &timeout, sizeof(timeout)) < 0)
        return false;
    r->family = genl_ctrl_resolve(r->cmd, "nl80211");
    r->group = genl_ctrl_resolve_grp(r->cmd, "nl80211", "mlme");
    if (r->family < 0 || r->group < 0)
        return false;
    return !nl_socket_modify_cb(r->cmd, NL_CB_VALID, NL_CB_CUSTOM, receive, r) &&
           !nl_socket_modify_cb(r->cmd, NL_CB_ACK, NL_CB_CUSTOM, complete, r) &&
           !nl_socket_modify_cb(r->cmd, NL_CB_FINISH, NL_CB_CUSTOM, complete, r);
}

/* The D80 drops carrier even for a new association to the same BSSID. */
static bool same_link(const struct station *s)
{
    unsigned int generation;
    return s->index && s->index == if_nametoindex("wlan0") &&
           number(NETDEV "carrier_changes", &generation) && generation == s->generation;
}

static bool online(void)
{
    char state[16];
    FILE *f = fopen(NETDEV "operstate", "r");
    if (!f)
        return false;
    bool up = fgets(state, sizeof(state), f) && !strcmp(state, "up\n");
    fclose(f);
    return up;
}

static bool discover(struct radio *r)
{
    struct station *s = &r->sta;
    *s = (struct station){ .index = if_nametoindex("wlan0") };
    unsigned int carrier;
    return s->index && d80() && online() && number(NETDEV "carrier_changes", &s->generation) &&
           number(NETDEV "carrier", &carrier) && carrier &&
           request(r, NL80211_CMD_GET_INTERFACE, 0) && s->freq >= 5000 && s->freq < 5900 &&
           request(r, NL80211_CMD_GET_SCAN, 0) && s->supported && same_link(s);
}

static bool notify(struct radio *r, int width)
{
    const struct station before = r->sta;
    /* Subscribe only for the exchange. Cookies can be reused, so never
     * match a TX status queued while monitoring another association. */
    struct nl_sock *events = nl_socket_alloc();
    if (!events)
        return false;
    bool ok = false;
    nl_socket_disable_seq_check(events);
    if (genl_connect(events) < 0 || nl_socket_add_membership(events, r->group) < 0 ||
        nl_socket_modify_cb(events, NL_CB_VALID, NL_CB_CUSTOM, receive, r) < 0)
        goto out;
    for (int i = 0; i < 2; i++) {
        if (!same_link(&before) || !discover(r) || !same_link(&before) ||
            memcmp(before.ap, r->sta.ap, 6) || memcmp(before.mac, r->sta.mac, 6) ||
            before.freq != r->sta.freq ||
            (stopping && width == NARROW))
            break;
        r->ack = 0;
        r->submitted = false;
        if (request(r, NL80211_CMD_FRAME, width) && r->submitted) {
            int64_t deadline = clock_ms() + 500;
            while (!r->ack && read_until(events, deadline))
                continue;
        }
        printf("%lld request=%d ack=%d attempt=%d\n",
               (long long)clock_ms(), width, r->ack, i + 1);
        if (r->ack == 1) {
            ok = true;
            break;
        }
        if (i == 0)
            poll(NULL, 0, 150);
    }
out:
    nl_socket_free(events);
    /* Never apply this result or a rollback to the next association. */
    r->sta = before;
    return ok && same_link(&before);
}

/* Once the association ends there is no width limit to withdraw from it. */
static bool restore_if_current(struct radio *r)
{
    if (!same_link(&r->sta) || notify(r, NORMAL) || !same_link(&r->sta))
        return true;
    fprintf(stderr, "Could not confirm 80 MHz restore on the current link\n");
    return false;
}

static int monitor(struct radio *r)
{
    struct policy policy = {0};
    bool active = false;
    int64_t fast_until = clock_ms() + 2000;
    while (!stopping) {
        if (!active || !same_link(&r->sta)) {
            if (active)
                fast_until = clock_ms() + 2000;
            policy = (struct policy){0};
            active = discover(r);
            if (!active) {
                poll(NULL, 0, clock_ms() < fast_until ? 80 : 1500);
                continue;
            }
            printf("%lld associated width=80 OMN=1\n", (long long)clock_ms());
        }
        r->sta.signal = 0;
        if (!request(r, NL80211_CMD_GET_STATION, 0)) {
            if (policy.narrow && !restore_if_current(r))
                return 1;
            active = false;
            fast_until = clock_ms() + 2000;
            poll(NULL, 0, 100);
            continue;
        }
        int width = target(&policy, r->sta.signal, clock_ms());
        if (width && !stopping) {
            printf("%lld signal=%d target=%d\n",
                   (long long)clock_ms(), r->sta.signal, width);
            bool ok = notify(r, width);
            sent(&policy, width, ok, clock_ms());
            if (!ok && width == NARROW) {
                /* A lost ACK can still leave the AP in the requested mode. */
                if (!restore_if_current(r))
                    return 1;
            }
        }
        poll(NULL, 0, PERIOD_MS);
    }
    if (policy.narrow && !restore_if_current(r))
        return 1;
    return 0;
}

int main(int argc, char **argv)
{
    if (argc != 2 || (strcmp(argv[1], "check") && strcmp(argv[1], "auto") &&
                      strcmp(argv[1], "restore"))) {
        fprintf(stderr, "Usage: %s check|auto|restore\n", argv[0]);
        return 2;
    }
    struct sigaction action = { .sa_handler = stop, .sa_flags = SA_RESTART };
    sigemptyset(&action.sa_mask);
    if (sigaction(SIGINT, &action, NULL) || sigaction(SIGTERM, &action, NULL) ||
        sigaction(SIGHUP, &action, NULL)) {
        perror("sigaction");
        return 1;
    }
    setvbuf(stdout, NULL, _IOLBF, 0);
    struct radio r = {0};
    int rc = 1;
    if (!d80() || !open_radio(&r)) {
        fprintf(stderr, "Expected wlan0 on an SDIO D80 and nl80211 access\n");
    } else if (!strcmp(argv[1], "auto")) {
        rc = monitor(&r);
    } else if (!discover(&r)) {
        fprintf(stderr, "No associated OMN-capable 5 GHz AP on an 80 MHz link\n");
    } else if (!strcmp(argv[1], "check")) {
        puts("Associated 5 GHz station, 80 MHz, AP advertises OMN");
        rc = 0;
    } else {
        rc = notify(&r, NORMAL) ? 0 : 1;
    }
    if (r.cmd)
        nl_socket_free(r.cmd);
    return rc;
}
