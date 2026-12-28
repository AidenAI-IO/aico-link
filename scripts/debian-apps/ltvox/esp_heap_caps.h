#pragma once
#include <arm_neon.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#define MALLOC_CAP_SPIRAM 0
#define MALLOC_CAP_8BIT 0
#define heap_caps_free free

static inline size_t heap_caps_get_largest_free_block(int) { return SIZE_MAX; }

static inline void *heap_caps_aligned_calloc(size_t align, size_t count, size_t size, int) {
    if (size && count > SIZE_MAX / size) return nullptr;
    void *ptr = nullptr;
    if (posix_memalign(&ptr, align, count * size)) return nullptr;
    return memset(ptr, 0, count * size);
}
