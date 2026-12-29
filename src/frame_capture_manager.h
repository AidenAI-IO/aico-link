#pragma once

#include "frame_service_defaults.h"
#include "frame_service_server.h"
#include <atomic>
#include <chrono>
#include <condition_variable>
#include <functional>
#include <mutex>
#include <thread>
#include <vector>

namespace aico {

struct CapturedFrame {
    FrameMetadata metadata;
    std::vector<uint8_t> data;
    std::shared_ptr<const FrameImage> image;
};

class FrameCaptureSource {
public:
    // Wait between HDMI timing probes, returning false if demand went away.
    using WaitForSignal = std::function<bool(int delay_ms)>;
    virtual ~FrameCaptureSource() {}
    virtual bool open(const WaitForSignal& wait) = 0;
    // Pause capture DMA while keeping the device and its mapped buffers open.
    virtual bool pause() { return true; }
    // Resume capture DMA before an on-demand frame request.
    virtual bool resume(const WaitForSignal&) { return true; }
    virtual bool capture(CapturedFrame* frame) = 0;
    virtual bool capture_stream(CapturedFrame* frame) { return capture(frame); }
    // True only when a timed-out stream was paused and the receiver has
    // regained the same input mode. Otherwise the worker must close it.
    virtual bool pause_for_rearm() { return false; }
    // Dequeue and release a warm-up frame without copying its payload.
    virtual bool discard() {
        CapturedFrame frame;
        return capture(&frame);
    }
    // False leaves cleanup pending. Do not reopen until it succeeds.
    virtual bool close() = 0;
};

struct FrameCaptureManagerOptions {
    int recovery_initial_backoff_ms = 1000;
    int recovery_max_backoff_ms = 30000;
    // Cap retries before the first frame of an active session. Idle never retries.
    int recovery_idle_max_backoff_ms = 30000;
    int request_timeout_ms = kDefaultFrameWaitMs;
    int warmup_frames = 0;
};

class FrameCaptureManager {
public:
    FrameCaptureManager(FrameCaptureSource* source,
                        FrameServiceServer* server,
                        const FrameCaptureManagerOptions& options);
    ~FrameCaptureManager();

    bool start();
    void stop();
    void request_restart();
    void set_streaming(bool enabled);
    FrameServiceStatus capture(uint32_t timeout_ms, CapturedFrame* frame);
    bool is_running() const;

private:
    void run();
    bool close_source();
    void maybe_start_jpeg_warmup(const CapturedFrame& frame);
    void recover(int* backoff_ms,
                 int max_backoff_ms,
                 const char* error,
                 bool count_failure,
                 std::chrono::steady_clock::time_point failed_at = std::chrono::steady_clock::now());
    int initial_backoff_ms() const {
        return options_.recovery_initial_backoff_ms > 0
            ? options_.recovery_initial_backoff_ms
            : 1;
    }

    FrameCaptureSource* source_;
    FrameServiceServer* server_;
    FrameCaptureManagerOptions options_;
    std::atomic<bool> running_;
    std::atomic<bool> restart_requested_;
    std::thread thread_;
    std::thread jpeg_warmup_thread_;
    std::atomic<bool> jpeg_warmup_running_;
    uint64_t received_requests_;
    uint64_t recovery_count_;
    bool have_jpeg_warmup_key_;
    bool jpeg_warmup_dma_ = false;
    uint32_t jpeg_warmup_width_;
    uint32_t jpeg_warmup_height_;
    std::mutex request_mutex_;
    std::mutex mutex_;
    std::condition_variable work_cv_;
    std::condition_variable capture_cv_;
    bool streaming_;
    bool demand_locked() const {
        return streaming_ || completed_generation_ < requested_generation_;
    }
    uint64_t requested_generation_;
    uint64_t completed_generation_;
    FrameServiceStatus completed_status_;
    CapturedFrame completed_frame_;
};

}  // namespace aico
