#pragma once

#include <cstddef>
#include <cstdint>
#include <cstring>
#include <string>
#include <unistd.h>

namespace aico {

// On the fixed Pico Zero profile CIF reports the negotiated bytesused even
// after a short CSI frame. Mark the last 16 bytes of both packed NV16
// regions while the mmap buffer is CPU-owned, before handing it to DMA.
class Lt7911dFrameGuard {
public:
    static const size_t kPlane = 1920U * 1080U;

    static bool fixed_profile(const char* subdev) {
        if (!subdev || !*subdev) return false;
        const char* slash = std::strrchr(subdev, '/');
        const std::string path = std::string("/sys/class/video4linux/") +
            (slash ? slash + 1 : subdev) + "/device/of_node/lontium,fixed-1080p60";
        return access(path.c_str(), F_OK) == 0;
    }

    static bool prepare(void* buffer, size_t capacity) {
        if (!buffer || capacity < 2 * kPlane) return false;
        uint8_t* data = static_cast<uint8_t*>(buffer);
        for (size_t i = 0; i < kMarkerSize; ++i) {
            data[kPlane - kMarkerSize + i] = marker(i);
            data[2 * kPlane - kMarkerSize + i] = marker(i);
        }
        return true;
    }

    // RV1106 timestamps CSI buffers at frame start (CLOCK_MONOTONIC).
    // A missing frame boundary can merge two partial images, overwriting
    // both markers. Only accept a fresh readout lasting one 60 Hz period.
    static bool complete(const void* buffer, size_t bytes, uint64_t start_us,
                         uint64_t now_us) {
        if (!buffer || bytes < 2 * kPlane || !start_us || now_us < start_us)
            return false;
        // The board usually reports 16.5 ms at dequeue, with occasional
        // scheduling jitter. Reject early completion and stale queued frames.
        const uint64_t age = now_us - start_us;
        if (age < 15900 || age > 18000) return false;
        const uint8_t* data = static_cast<const uint8_t*>(buffer);
        return overwritten(data + kPlane) && overwritten(data + 2 * kPlane);
    }

private:
    static const size_t kMarkerSize = 16;
    static uint8_t marker(size_t i) { return static_cast<uint8_t>(i * 47); }

    static bool overwritten(const uint8_t* end) {
        const uint8_t* tail = end - kMarkerSize;
        for (size_t i = 0; i < kMarkerSize; ++i) {
            if (tail[i] != marker(i)) return true;
        }
        return false;
    }
};

}  // namespace aico
