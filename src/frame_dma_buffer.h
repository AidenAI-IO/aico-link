#pragma once

#include "aico_sdk.h"
#include "frame_image.h"
#include <memory>

namespace aico {

// A bounded pool of independent, VENC-aligned NV12 images. A frame lease keeps
// the pool alive through recovery and returns its slot after the last reader.
class FrameDmaPool {
public:
    FrameDmaPool();
    ~FrameDmaPool();
    std::shared_ptr<const FrameImage> copy_frame(const VideoFrame& frame, int dma_fd,
                                                 bool nv16_to_nv12 = false);
    void reset();

private:
    class State;
    std::shared_ptr<State> state_;
    bool unavailable_;
};

}  // namespace aico
