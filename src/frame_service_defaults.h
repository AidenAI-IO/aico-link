#pragma once

#include <cstddef>
#include <cstdint>
#include <string>

namespace aico {

static const size_t kDefaultFrameServiceRingSize = 3;
static const double kDefaultFrameServiceFps = 3.0;
static const uint32_t kDefaultScreenshotMaxEdge = 960;
static const int kDefaultScreenshotJpegQuality = 20;

inline bool is_lt7911d_bridge(const std::string& name) {
    return name.find("LT7911D") != std::string::npos ||
           name.find("lt7911d") != std::string::npos;
}

inline std::string frame_service_capture_mode(const std::string& requested,
                                              const std::string& bridge_name) {
    if (requested != "auto") {
        return requested;
    }
    const bool capture_422 = bridge_name.find("rk628-csi") != std::string::npos ||
                             is_lt7911d_bridge(bridge_name);
    return capture_422 ? "nv16-to-nv12" : "nv12";
}

}
