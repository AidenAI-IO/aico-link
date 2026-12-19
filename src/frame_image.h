#pragma once

#include "frame_active_area.h"

#include <cstdint>
#include <vector>

namespace aico {

struct FrameLumaView;
struct FrameNV12View;
struct FrameMetadata;
struct FrameTiming;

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
    virtual bool encode_jpeg(int quality, std::vector<uint8_t>* output,
                             FrameTiming* timing = nullptr) const = 0;
    virtual bool dma_view(FrameDmaView*) const { return false; }
    virtual bool active_area(FrameActiveArea*) const { return false; }
    // Synchronized read-only Y plane, valid until this image is released.
    virtual bool luma_view(FrameLumaView*) const { return false; }
    virtual bool nv12_view(FrameNV12View*) const { return false; }
    // Packed RGB content only. The helper owns letterbox padding and tensor stride.
    virtual bool resize_rgb(const FrameMetadata&, uint32_t, uint32_t,
                            std::vector<uint8_t>*, FrameTiming* = nullptr) const { return false; }
    virtual bool encode_jpeg_crop(int, uint32_t, uint32_t, uint32_t, uint32_t,
                                  std::vector<uint8_t>*, FrameTiming* = nullptr) const { return false; }
};

}  // namespace aico
