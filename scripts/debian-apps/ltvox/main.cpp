// Linux single-utterance frontend. The Agent owns segmentation and playback.
#include "live8.h"
#include "tri_voice.h"
#include "c3_arena.h"
#include <cerrno>
#include <cstdio>
#include <unistd.h>

extern "C" const uint8_t ch8_acoustic[], ch8_vocoder[], ch8_lex[];
uint8_t *ch8_wide_buf, *ch8_s3_tile;
alignas(16) uint8_t ch8_voc_buf[C3_WORK_OFFSET + C3_WORK_BYTES];
int ch8_overflow;
int64_t ch8_acoustic_us;
void ch8_service() {}
void ch8_preload(const void *, unsigned) {}
void ch8_flow_stage(int, int) {}

static int write_pcm(void *, const int16_t *samples, int count) {
    const auto *data = reinterpret_cast<const uint8_t *>(samples);
    size_t remaining = count * sizeof(*samples);
    while (remaining) {
        ssize_t n = write(STDOUT_FILENO, data, remaining);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return -1;
        data += n;
        remaining -= n;
    }
    return 0;
}

int main() {
    char text[4096];
    size_t size = fread(text, 1, sizeof(text), stdin);
    if (ferror(stdin) || !size || size == sizeof(text)) return 2;

    // Asset sizes are fixed by the pinned U16 release. Transpose each NEON
    // panel on demand instead of allocating a full cache for each sentence.
    Ch8Voice voice = {ch8_acoustic, 441484, ch8_vocoder, 135792, ch8_lex, 735408};
    Ch8Utterance stats{};
    ch8_voice_select(1);
    int rc = ch8_say_utf8(&voice, text, size, 3, ch8_voc_buf + C3_WORK_OFFSET,
                          C3_WORK_BYTES, write_pcm, nullptr, &stats);
    if (rc || stats.consumed != size) {
        fprintf(stderr, "LtVox synthesis error %d after %zu bytes\n", rc, stats.consumed);
        return 1;
    }
    return 0;
}
