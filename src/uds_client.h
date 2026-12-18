#pragma once

#include "uds_message.h"
#include <string>
#include <vector>

namespace aico {

// The caller owns the returned fd, or receives -1 on failure.
int uds_connect(const std::string& socket_path, uint32_t timeout_ms = 5000);

FrameServiceStatus uds_request_once(const std::string& socket_path,
                                    const std::string& request_json,
                                    const std::vector<uint8_t>& request_payload,
                                    UdsMessage* response,
                                    uint32_t timeout_ms = 5000);

}  // namespace aico
