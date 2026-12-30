#pragma once

#include "frame_ring_buffer.h"
#include "frame_capture_watchdog.h"
#include "frame_grounding.h"
#include "uds_server.h"
#include "cJSON/cJSON.h"
#include <atomic>
#include <condition_variable>
#include <functional>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

namespace aico {

class FrameServiceServer {
public:
    typedef std::function<FrameServiceStatus(uint32_t timeout_ms,
                                             FrameMetadata* metadata,
                                             std::vector<uint8_t>* data)> CaptureHandler;

    FrameServiceServer(const char* socket_path, size_t ring_capacity,
                       FrameDetector detector = detect_frame_controls);
    ~FrameServiceServer();

    FrameServiceStatus start();
    void stop();

    FrameServiceStatus append_frame(const FrameMetadata& metadata,
                                    const uint8_t* data,
                                    size_t bytes,
                                    uint64_t* seq_out);

    void set_state(const std::string& state);
    void set_capture_handler(const CaptureHandler& handler);
    // The handler must only signal the capture worker, without calling back
    // into this server. It is invoked under mutex_ to order subscriptions.
    // Replacements apply when the next subscription group starts.
    void set_stream_handler(const std::function<void(bool)>& handler);
    void publish_stream_frame(const FrameMetadata& metadata, std::vector<uint8_t>&& data,
                               std::shared_ptr<const FrameImage> image = {}, uint64_t generation = 0);
    void invalidate_stream_frame();
    uint64_t stream_generation() const { return stream_generation_.load(); }
    bool has_capture_sessions() const;
    void set_restart_handler(const std::function<void()>& handler);
    void record_recovery(const std::string& error, bool count_failure);
    FrameCaptureWatchdog& capture_watchdog() { return capture_watchdog_; }

private:
    void handle_request(const UdsMessage& request, int fd);
    void serve_capture_session(int fd);
    bool begin_stream(uint32_t& count, uint64_t* recovery_generation = nullptr);
    void end_stream(uint32_t& count);
    void serve_video_stream(cJSON* request, int fd);
    FrameServiceStatus write_frame_response(int fd, const char* method,
                                            std::shared_ptr<const FrameBufferFrame> frame,
                                            bool stale, cJSON* request, FrameTiming* timing = nullptr);
    bool is_recovering() const;
    void record_serve_latency(uint64_t started_ns);
    void record_capture_copy_latency(uint64_t started_ns);
    double avg_frame_serve_latency_ms() const;
    bool acquire_payload_send_slot();
    void release_payload_send_slot();
    FrameServiceStatus write_payload_message(int fd,
                                             const std::string& header,
                                             const std::vector<uint8_t>& payload);

    std::unique_ptr<UdsServer> uds_server_;
    FrameRingBuffer ring_;
    FrameCaptureWatchdog capture_watchdog_;
    const FrameDetector detector_;
    std::string state_;
    bool running_;
    mutable std::mutex mutex_;
    std::condition_variable frame_cv_;
    std::condition_variable payload_cv_;
    CaptureHandler capture_handler_;
    std::function<void(bool)> stream_handler_;
    std::function<void(bool)> active_stream_handler_;
    uint32_t active_video_streams_;
    uint32_t active_capture_sessions_;
    std::atomic<uint64_t> stream_generation_;
    uint64_t recovery_generation_;
    uint64_t invalidated_through_seq_ = 0;
    std::shared_ptr<const FrameBufferFrame> stream_frame_;
    std::function<void()> restart_handler_;
    uint64_t on_demand_latest_seq_;
    uint64_t on_demand_capture_ts_ns_;
    double avg_frame_serve_latency_ms_;
    uint32_t serve_latency_samples_;
    double avg_capture_copy_latency_ms_;
    uint32_t capture_copy_latency_samples_;
    uint32_t consecutive_failures_;
    std::string last_error_;
    uint64_t last_recovery_ts_;
    uint64_t capture_request_count_;
    uint32_t active_payload_sends_;
    uint32_t max_payload_sends_;
};

}  // namespace aico
