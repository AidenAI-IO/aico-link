#pragma once

#include <cstddef>
#include <cstdint>
#include <string>

namespace aico {

static const size_t kDefaultFrameServiceRingSize = 3;
static const double kDefaultFrameServiceFps = 3.0;
// Restoring EDID and locking a 1080p60 RK628 input can take over six seconds.
static const uint32_t kDefaultFrameWaitMs = 10000;
static const uint32_t kDefaultScreenshotMaxEdge = 960;
static const int kDefaultScreenshotJpegQuality = 20;

inline std::string frame_service_capture_mode(const std::string& requested,
                                              const std::string& bridge_name) {
    if (requested != "auto") {
        return requested;
    }
    return bridge_name.find("rk628-csi") != std::string::npos ? "nv16-to-nv12" : "nv12";
}

}
