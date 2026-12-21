#pragma once

#include <chrono>
#include <cstdint>

namespace aico {

// Request-local, never attached to a shared frame. Video and warm-up calls
// pass nullptr and do not collect screenshot diagnostics.
struct FrameTiming {
    using Clock = std::chrono::steady_clock;
    Clock::time_point last = Clock::now();
    uint32_t sync_us = 0, copy_us = 0, crop_us = 0, write_us = 0, grounding_us = 0;
    uint32_t progress_us = 0, detector_us = 0, inference_us = 0, render_us = 0;
    uint32_t rga_us = 0;
    bool rga_rgb = false, rga_reused = false;
    uint32_t lock_us = 0, config_us = 0, send_us = 0, wait_us = 0, jpeg_copy_us = 0;
    uint32_t width = 0, height = 0;
    bool dma_jpeg = false;

    void mark(uint32_t& stage) {
        const auto now = Clock::now();
        stage += std::chrono::duration_cast<std::chrono::microseconds>(now - last).count();
        last = now;
    }
};

}  // namespace aico
