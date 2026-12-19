#pragma once

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

// Only phone screenshots up to 1080p use the native path. Other sizes keep
// the Agent's existing decoder. The caller owns the packed RGB result (free).
#define GROUNDING_MAX_JPEG (4u * 1024u * 1024u)
uint8_t *decode_grounding_jpeg(const uint8_t *data, size_t size, uint32_t width, uint32_t height);

#ifdef __cplusplus
}
#endif
