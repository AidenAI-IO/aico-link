#pragma once

#include "frame_active_area.h"

#include <cstdint>
#include <vector>

namespace aico {

struct FrameDmaView {
    void* handle = nullptr;
    uint32_t virtual_width = 0;
    uint32_t virtual_height = 0;
};

// Owns an immutable image independently of the camera's queued buffers.
// Implementations may retain DMA storage and materialize raw bytes on demand.
class FrameImage {
public:
    virtual ~FrameImage() {}
    virtual bool copy_raw(std::vector<uint8_t>* output) const = 0;
    virtual bool encode_jpeg(int quality, std::vector<uint8_t>* output) const = 0;
    virtual bool dma_view(FrameDmaView*) const { return false; }
    virtual bool active_area(FrameActiveArea*) const { return false; }
    virtual bool encode_jpeg_crop(int, uint32_t, uint32_t, uint32_t, uint32_t,
                                  std::vector<uint8_t>*) const { return false; }
};

}  // namespace aico
