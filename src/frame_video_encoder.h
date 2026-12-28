#pragma once

#include "frame_image.h"
#include "frame_service_protocol.h"
#include <chrono>
#include <memory>
#include <vector>

namespace aico {

// Per subscription, retain only the bounds, never the DMA image. A rotation
// can keep the HDMI dimensions unchanged, so expire even a valid rectangle.
class VideoActiveAreaSampler {
public:
    using Clock = std::chrono::steady_clock;

    void apply(const FrameImage& image, FrameMetadata& metadata, Clock::time_point now) {
        const bool refresh = now >= next_sample_ || metadata.width != width_ || metadata.height != height_;
        if (refresh) {
            width_ = metadata.width;
            height_ = metadata.height;
            next_sample_ = now + std::chrono::milliseconds(200);
            if (!image.active_area(&area_)) area_ = FrameActiveArea{};
        }
        metadata.active_x = area_.x;
        metadata.active_y = area_.y;
        metadata.active_width = area_.width;
        metadata.active_height = area_.height;
        metadata.active_cached = !refresh && area_.width > 0 && area_.height > 0;
    }

private:
    Clock::time_point next_sample_{};
    uint32_t width_ = 0, height_ = 0;
    FrameActiveArea area_;
};

// One low-latency Annex B H.264/H.265 encoder per subscription. Input DMA ownership
// remains with the immutable image until SendFrame/GetStream have completed.
class FrameVideoEncoder {
public:
    FrameVideoEncoder();
    ~FrameVideoEncoder();
    bool encode(const std::shared_ptr<const FrameImage>& image,
                const FrameMetadata& metadata, const std::string& codec,
                uint32_t fps, uint32_t bitrate,
                std::vector<uint8_t>* output);
private:
    class State;
    std::unique_ptr<State> state_;
};

}  // namespace aico
