#pragma once

#include <cstdint>
#include <vector>

namespace aico {

// Owns an immutable image independently of the camera's queued buffers.
// Implementations may retain DMA storage and materialize raw bytes on demand.
class FrameImage {
public:
    virtual ~FrameImage() {}
    virtual bool copy_raw(std::vector<uint8_t>* output) const = 0;
    virtual bool encode_jpeg(int quality, std::vector<uint8_t>* output) const = 0;
    virtual bool encode_jpeg_crop(int, uint32_t, uint32_t, uint32_t, uint32_t,
                                  std::vector<uint8_t>*) const { return false; }
};

}  // namespace aico
