#pragma once

#include "frame_service_protocol.h"
#include <string>
#include <functional>
#include <vector>

namespace aico {

struct UdsMessage {
    std::string header_json;
    std::vector<uint8_t> payload;
};

FrameServiceStatus write_uds_message(int fd,
                                     const std::string& header_json,
                                     const std::vector<uint8_t>& payload);
FrameServiceStatus read_uds_message(int fd, UdsMessage* out);
// A canceled read returns TIMEOUT. The caller must discard the partial stream.
FrameServiceStatus read_uds_message(int fd, UdsMessage* out, const std::function<bool()>& keep_reading);

}  // namespace aico
