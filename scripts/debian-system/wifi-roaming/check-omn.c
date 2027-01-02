#include <assert.h>
#include "omn-policy.h"

static void capabilities(void)
{
    uint8_t ies[] = { 1, 1, 0x82, 127, 8, 0, 0, 0, 0, 0, 0, 0, 0x40 };
    for (size_t length = 0; length < sizeof(ies); length++)
        assert(!supports_omn(ies, length));
    assert(supports_omn(ies, sizeof(ies)));
    ies[12] = 0x80;
    assert(!supports_omn(ies, sizeof(ies)));
    ies[12] = 0x40;
    ies[4] = 255;
    assert(!supports_omn(ies, sizeof(ies)));
}

static void widths(void)
{
    const uint8_t ap[6] = { 2, 1, 2, 3, 4, 5 };
    const uint8_t sta[6] = { 2, 6, 7, 8, 9, 10 };
    uint8_t frame[27];
    assert(!build_omn(frame, ap, sta, 20));
    assert(build_omn(frame, ap, sta, 40));
    assert(frame[0] == 0xd0 && frame[24] == 21 && frame[25] == 2);
    assert(!memcmp(frame + 4, ap, 6) && !memcmp(frame + 10, sta, 6));
    assert(!memcmp(frame + 16, ap, 6) && frame[26] == 1);
    assert(build_omn(frame, ap, sta, 80) && frame[26] == 2);
}

static void transitions(void)
{
    struct policy p = {0};
    assert(!target(&p, -78, 0));
    assert(!target(&p, -111, 250));
    assert(!target(&p, -75, 500));
    assert(target(&p, -81, 750) == 40);
    sent(&p, 40, false, 800);
    assert(!p.narrow);
    for (int t = 1000; t < 15800; t += 250)
        assert(!target(&p, -83, t));
    assert(target(&p, -80, 16000) == 40);
    sent(&p, 40, true, 16000);
    for (int t = 16250; t < 21000; t += 250)
        assert(!target(&p, -60, t));
    assert(!target(&p, -67, 21000));
    for (int i = 0; i < 7; i++)
        assert(!target(&p, -65, 21250 + i * 250));
    assert(target(&p, -60, 23000) == 80);
    sent(&p, 80, false, 23100);
    assert(p.narrow);
    for (int t = 23200; t < 38100; t += 250)
        assert(!target(&p, -58, t));
    assert(target(&p, -58, 38100) == 80);
    sent(&p, 80, true, 38200);
    assert(!p.narrow);
    for (int t = 38500; t < 44500; t += 250)
        assert(!target(&p, -73, t));
}

int main(void)
{
    capabilities();
    widths();
    transitions();
    return 0;
}
