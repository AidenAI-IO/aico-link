#pragma once

#include <cstddef>
#include <cstdint>

namespace aico {

struct FrameActiveArea {
    uint32_t x = 0, y = 0, width = 0, height = 0;
};

// Inspect bounded luma samples in this exact immutable source frame. Do not
// reuse a rectangle from another frame: rotations can retain HDMI dimensions.
// Near-black content cannot establish screen bounds and intentionally fails.
inline bool detect_luma_active_area(const uint8_t* luma, size_t bytes,
                                    uint32_t width, uint32_t height, uint32_t stride,
                                    FrameActiveArea* area) {
    if (!luma || !area || width < 2 || height < 2 || width > 4096 || height > 4096 ||
        stride < width || static_cast<uint64_t>(stride) * height > bytes) return false;
    const auto column_visible = [&](uint32_t x) {
        unsigned int visible = 0;
        for (uint32_t sample = 0; sample < 32; ++sample) {
            const uint32_t y = sample * (height - 1) / 31;
            if (luma[static_cast<size_t>(y) * stride + x] > 24 && ++visible >= 2) return true;
        }
        return false;
    };
    uint32_t left = 0, right = width;
    while (left < right && !column_visible(left)) ++left;
    while (right > left && !column_visible(right - 1)) --right;
    if (right - left < 2) return false;
    const auto row_visible = [&](uint32_t y) {
        unsigned int visible = 0;
        for (uint32_t sample = 0; sample < 32; ++sample) {
            const uint32_t x = left + sample * (right - left - 1) / 31;
            if (luma[static_cast<size_t>(y) * stride + x] > 24 && ++visible >= 2) return true;
        }
        return false;
    };
    uint32_t top = 0, bottom = height;
    while (top < bottom && !row_visible(top)) ++top;
    while (bottom > top && !row_visible(bottom - 1)) --bottom;
    if (bottom - top < 2) return false;
    area->x = left; area->y = top; area->width = right - left; area->height = bottom - top;
    return true;
}
}  // namespace aico
