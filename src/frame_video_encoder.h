#pragma once

#include "frame_image.h"
#include "frame_service_protocol.h"
#include <memory>
#include <vector>

namespace aico {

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
