#pragma once

#include "ui_grounding/grounding_socket.h"
#include <functional>
#include <string>
#include <vector>

namespace aico {

struct FrameTiming;

struct DetectorImage {
    uint32_t width, height;  // original cropped JPEG dimensions
    const std::vector<uint8_t>& jpeg;
    const std::vector<uint8_t>& resized_rgb;  // optional packed letterbox content
};

using FrameDetector = std::function<bool(const DetectorImage&, GroundingDetections*)>;

bool detect_frame_controls(const DetectorImage& image, GroundingDetections* detections);

// Appends a second JPEG on success. On error the original is still the entire
// payload. Returns the grounding object for the response header.
std::string ground_frame_jpeg(const FrameDetector& detect, uint32_t width, uint32_t height,
                              const std::vector<uint8_t>& resized_rgb, int quality, std::vector<uint8_t>* payload,
                              std::vector<uint8_t>* nv12, FrameTiming* timing);

}  // namespace aico
