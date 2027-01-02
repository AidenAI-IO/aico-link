/* Operating Mode Notification policy for a single D80 association. */
#ifndef AICO_OMN_POLICY_H
#define AICO_OMN_POLICY_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

enum { NORMAL = 80, NARROW = 40 };

struct policy {
    unsigned int weak, strong;
    bool narrow;
    int64_t hold_until;
};

static bool supports_omn(const uint8_t *ie, size_t len)
{
    /* Extended Capabilities, bit 62. */
    while (len >= 2 && (size_t)ie[1] + 2 <= len) {
        if (ie[0] == 127 && ie[1] >= 8 && (ie[9] & 0x40))
            return true;
        size_t step = 2 + ie[1];
        len -= step;
        ie += step;
    }
    return false;
}

static int target(struct policy *p, int signal, int64_t now_ms)
{
    /* Ignore invalid RSSI and avoid bouncing on a single poll. */
    bool valid = signal >= -110 && signal < 0;
    p->weak = valid && signal <= -75 && !p->narrow ? p->weak + 1 : 0;
    p->strong = valid && signal >= -65 && p->narrow ? p->strong + 1 : 0;
    if (now_ms < p->hold_until)
        return 0;
    if (p->weak >= 2)
        return NARROW;
    if (p->strong >= 8)
        return NORMAL;
    return 0;
}

static void sent(struct policy *p, int width, bool ack, int64_t now_ms)
{
    p->weak = p->strong = 0;
    if (ack)
        p->narrow = width == NARROW;
    p->hold_until = now_ms + (ack ? 5000 : 15000);
}

static bool build_omn(uint8_t frame[27], const uint8_t ap[6],
                      const uint8_t station[6], int width)
{
    if (width != NARROW && width != NORMAL)
        return false;
    memset(frame, 0, 27);
    frame[0] = 0xd0; /* Action */
    memcpy(frame + 4, ap, 6);
    memcpy(frame + 10, station, 6);
    memcpy(frame + 16, ap, 6);
    frame[24] = 21; /* VHT */
    frame[25] = 2;  /* Operating Mode Notification */
    /* The D80 advertises one receive stream. Bits 4..6 encode NSS minus one. */
    frame[26] = width == NARROW ? 1 : 2;
    return true;
}
#endif
