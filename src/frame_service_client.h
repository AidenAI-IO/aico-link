#pragma once

#include "frame_service_defaults.h"
#include "frame_service_protocol.h"
#include <string>
#include <functional>
#include <vector>

namespace aico {

struct HealthResult {
    std::string state;
    std::string capture_mode;
    uint32_t active_video_streams = 0;
    uint32_t active_capture_sessions = 0;
    uint64_t latest_seq = 0;
    uint64_t frame_age_ms = 0;
    uint32_t ring_buffer_size = 0;
    uint32_t ring_buffer_used = 0;
    uint32_t consecutive_failures = 0;
    std::string last_error;
    uint64_t last_recovery_ts = 0;
    double avg_frame_serve_latency_ms = 0.0;
    double avg_capture_copy_latency_ms = 0.0;
};

struct FrameResult {
    FrameMetadata metadata;
    std::vector<uint8_t> data;
};

struct FrameListResult {
    std::vector<FrameMetadata> frames;
};

struct VideoStreamOptions {
    std::string format = "jpeg";
    uint32_t fps = 15;
    uint32_t quality = 80;
    uint32_t bitrate = 4000000;
    uint32_t timeout_ms = kDefaultFrameWaitMs;
    uint64_t since_seq = 0;
    bool crop_black = false;
};

// A dedicated subscription connection. Close it to stop streaming. Each read
// returns one complete raw/JPEG frame or Annex B H.264/H.265 access unit. JPEG
// frames can be saved as screenshots; H.264/H.265 require a video decoder.
// As with FrameServiceClient, callers serialize access to one instance.
class FrameVideoStream {
public:
    FrameVideoStream();
    ~FrameVideoStream();
    FrameServiceStatus open(const char* socket_path, const VideoStreamOptions& options = VideoStreamOptions());
    FrameServiceStatus read_frame(FrameResult* out);
    FrameServiceStatus read_frame(FrameResult* out, const std::function<bool()>& keep_reading);
    void close();

private:
    FrameVideoStream(const FrameVideoStream&) = delete;
    FrameVideoStream& operator=(const FrameVideoStream&) = delete;
    int fd_;
};

class FrameServiceClient {
public:
    explicit FrameServiceClient(const char* socket_path);

    FrameServiceStatus health(HealthResult* out);
    FrameServiceStatus latest_frame(uint64_t since_seq, uint32_t timeout_ms, FrameResult* out);
    FrameServiceStatus get_frame(uint64_t seq, FrameResult* out);
    FrameServiceStatus list_frames(uint32_t count, FrameListResult* out);
    FrameServiceStatus restart();

private:
    std::string socket_path_;
};

}  // namespace aico
