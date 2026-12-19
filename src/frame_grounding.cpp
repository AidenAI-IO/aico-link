#include "frame_grounding.h"
#include "frame_jpeg_encoder.h"
#include "frame_timing.h"
#include "ui_grounding/grounding_jpeg.h"
#include <algorithm>
#include <cstdlib>
#include <memory>
#include <poll.h>

namespace aico {
namespace {

const std::chrono::seconds grounding_budget(4);

#ifdef __linux__
// A per-syscall socket timeout would restart on every partial write/read.
bool wait_ready(int fd, short events, FrameTiming::Clock::time_point deadline) {
    const auto remaining = deadline - FrameTiming::Clock::now();
    if (remaining <= FrameTiming::Clock::duration::zero()) return false;
    pollfd p = {fd, events, 0};
    const int ms = std::chrono::duration_cast<std::chrono::milliseconds>(remaining).count();
    return poll(&p, 1, ms + 1) > 0 && (p.revents & events);
}

bool send_all(int fd, const void* src, size_t length, FrameTiming::Clock::time_point deadline) {
    const uint8_t* p = static_cast<const uint8_t*>(src);
    while (length) {
        if (!wait_ready(fd, POLLOUT, deadline)) return false;
        const ssize_t n = send(fd, p, length, MSG_NOSIGNAL);
        if (n <= 0) return false;
        p += n;
        length -= n;
    }
    return true;
}
#endif

// Match the legacy Agent's Set-of-Mark layout: two-pixel outlines, then
// labels in detector order above the top-left corner (inside at the top).
struct RGB { uint8_t r, g, b; };
const RGB colors[] = {{0,229,255}, {255,215,64}, {255,107,214}, {128,255,114}};
const uint8_t digits[][5] = {
    {7,5,5,5,7}, {2,6,2,2,7}, {7,1,7,4,7}, {7,1,7,1,7}, {5,5,7,1,1},
    {7,4,7,1,7}, {7,4,7,5,7}, {7,1,1,1,1}, {7,5,7,5,7}, {7,5,7,1,7}
};

void annotate(uint8_t* pixels, int width, int height, const GroundingDetections& result, bool nv12) {
    auto fill = [&](int x, int y, int w, int h, RGB c) {
        if (nv12) {
            // BT.601 limited range, in the same layout as the captured crop.
            const uint8_t luma = 16 + ((66*c.r + 129*c.g + 25*c.b + 128) >> 8);
            const uint8_t u = 128 + ((-38*c.r - 74*c.g + 112*c.b + 128) >> 8);
            const uint8_t v = 128 + ((112*c.r - 94*c.g - 18*c.b + 128) >> 8);
            const int left = std::max(0, x), right = std::min(width, x+w);
            if (left >= right) return;
            for (int j = std::max(0, y); j < std::min(height, y+h); ++j) {
                std::fill(pixels + j*width + left, pixels + j*width + right, luma);
                auto* uv = pixels + (height + j/2)*width;
                for (int i = left & ~1; i < right; i += 2) {
                    uv[i] = u;
                    uv[i+1] = v;
                }
            }
            return;
        }
        for (int j = std::max(0, y); j < std::min(height, y+h); ++j) {
            for (int i = std::max(0, x); i < std::min(width, x+w); ++i) {
                uint8_t* p = pixels + (j*width + i)*3;
                p[0] = c.r; p[1] = c.g; p[2] = c.b;
            }
        }
    };
    for (uint32_t i = 0; i < result.count; ++i) {
        const auto& box = result.boxes[i];
        const int w = box.right - box.left, h = box.bottom - box.top;
        const RGB c = colors[i%4];
        fill(box.left, box.top, w, std::min(2,h), c);
        fill(box.left, box.bottom-std::min(2,h), w, std::min(2,h), c);
        fill(box.left, box.top, std::min(2,w), h, c);
        fill(box.right-std::min(2,w), box.top, std::min(2,w), h, c);
    }
    const int s = std::max(2, std::min(width, height)/330);
    for (uint32_t i = 0; i < result.count; ++i) {
        const auto& box = result.boxes[i];
        const std::string label = std::to_string(i+1);
        const int w = (4*static_cast<int>(label.size())-1)*s+2, h = 5*s+2;
        int x = std::min<int>(box.left, width-w);
        const int y = std::min(height-h, box.top < h ? box.top : box.top-h);
        fill(x, y, w, h, colors[i%4]);
        for (char digit : label) {
            for (int row = 0; row < 5; ++row) {
                for (int col = 0; col < 3; ++col) {
                    if (digits[digit-'0'][row] & (4 >> col))
                        fill(x+1+col*s, y+1+row*s, s, s, {17,17,17});
                }
            }
            x += 4*s;
        }
    }
}

}  // namespace

bool detect_frame_controls(const DetectorImage& image, GroundingDetections* detections) {
#ifdef __linux__
    const auto deadline = FrameTiming::Clock::now() + grounding_budget;
    const auto open_helper = []() {
        int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0);
        if (fd < 0) return -1;
        sockaddr_un addr{};
        const socklen_t size = grounding_address(&addr);
        if (!connect(fd, reinterpret_cast<sockaddr*>(&addr), size) && grounding_same_user(fd))
            return fd;
        close(fd);
        return -1;
    };
    int fd = open_helper();
    if (fd < 0) return false;
    bool rgb = !image.resized_rgb.empty();
    if (rgb) {
        // A JPEG-only helper closes on an unknown command. Reconnect only
        // before sending pixels: a partial reply must never trigger re-inference.
        char ack;
        if (!send_all(fd, "R", 1, deadline) || !wait_ready(fd, POLLIN, deadline) ||
            recv(fd, &ack, 1, 0) != 1 || ack != 'R') {
            close(fd);
            if (FrameTiming::Clock::now() >= deadline) return false;
            fd = open_helper();
            if (fd < 0) return false;
            rgb = false;
        }
    }
    const auto& data = rgb ? image.resized_rgb : image.jpeg;
    const uint32_t header[] = {image.width, image.height, static_cast<uint32_t>(data.size())};
    const bool sent = (rgb || send_all(fd, "J", 1, deadline)) &&
                      send_all(fd, header, sizeof header, deadline) &&
                      send_all(fd, data.data(), data.size(), deadline);
    size_t received = 0;
    auto* bytes = reinterpret_cast<uint8_t*>(detections);
    while (sent && received < sizeof *detections && wait_ready(fd, POLLIN, deadline)) {
        const ssize_t n = recv(fd, bytes + received, sizeof *detections - received, 0);
        if (n <= 0) break;
        received += n;
    }
    close(fd);
    return received == sizeof *detections;
#else
    return false;
#endif
}

std::string ground_frame_jpeg(const FrameDetector& detect, uint32_t width, uint32_t height,
                              const std::vector<uint8_t>& resized_rgb, int quality, std::vector<uint8_t>* payload,
                              std::vector<uint8_t>* nv12, FrameTiming* timing) {
    const auto error = [](const char* message) {
        return std::string("{\"bytes\":0,\"elements\":[],\"error\":\"") + message + "\"}";
    };
    if (!width || !height || width > 2048 || height > 2048 || width*height > 1920*1080 ||
        payload->empty() || payload->size() > GROUNDING_MAX_JPEG)
        return error("unsupported image size");

    GroundingDetections result{};
    const auto start = FrameTiming::Clock::now();
    const auto deadline = start + grounding_budget;
    const bool detected = detect && detect({width, height, *payload, resized_rgb}, &result);
    const auto rendered_from = FrameTiming::Clock::now();
    if (timing) {
        timing->detector_us = std::chrono::duration_cast<std::chrono::microseconds>(rendered_from-start).count();
        timing->inference_us = result.inference_us;
    }
    if (rendered_from >= deadline) return error("grounding deadline exceeded");
    if (!detected) return error("detector unavailable");
    if (result.count > GROUNDING_BOX_LIMIT) return error("invalid detections");
    std::string elements = "[";
    for (uint32_t i = 0; i < result.count; ++i) {
        const auto& b = result.boxes[i];
        if (b.left >= b.right || b.top >= b.bottom || b.right > width || b.bottom > height)
            return error("invalid detection bounds");
        if (i) elements += ",";
        elements += "{\"id\":" + std::to_string(i+1) + ",\"center\":[" +
                    std::to_string((b.left+b.right+1)/2) + "," + std::to_string((b.top+b.bottom+1)/2) +
                    "],\"box\":[" + std::to_string(b.left) + "," + std::to_string(b.top) + "," +
                    std::to_string(b.right) + "," + std::to_string(b.bottom) + "]}";
    }
    elements += "]";
    std::vector<uint8_t> marked;
    if (result.count == 0) {
        marked = *payload;
    } else if (nv12 && !(width & 1U) && !(height & 1U) && nv12->size() == width*height*3/2) {
        annotate(nv12->data(), width, height, result, true);
        FrameMetadata meta{};
        meta.width = width;
        meta.height = height;
        meta.pixel_format = "nv12";
        meta.bytes = nv12->size();
        if (!encode_yuv_to_jpeg_hw(*nv12, meta, quality, &marked,
                                   nullptr, nullptr, nullptr, nullptr, 0, false) || marked.empty())
            return error("JPEG encode failed");
    } else {
        std::unique_ptr<uint8_t, decltype(&free)> rgb(
            decode_grounding_jpeg(payload->data(), payload->size(), width, height), free);
        if (!rgb) return error("JPEG decode failed");
        annotate(rgb.get(), width, height, result, false);
        if (!encode_frame_to_jpeg_hw(rgb.get(), width, height, quality, &marked,
                                     nullptr, nullptr, nullptr, nullptr, 0, false) || marked.empty())
            return error("JPEG encode failed");
    }
    const auto end = FrameTiming::Clock::now();
    if (timing)
        timing->render_us = std::chrono::duration_cast<std::chrono::microseconds>(end-rendered_from).count();
    if (end >= deadline) return error("grounding deadline exceeded");
    payload->insert(payload->end(), marked.begin(), marked.end());
    return "{\"bytes\":" + std::to_string(marked.size()) + ",\"inference_us\":" +
           std::to_string(result.inference_us) + ",\"elements\":" + elements + "}";
}

}  // namespace aico
