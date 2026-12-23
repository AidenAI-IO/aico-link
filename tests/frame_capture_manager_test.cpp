#include "doctest.h"
#include "aico_log.h"
#include "frame_capture_manager.h"
#include "frame_service_client.h"
#include "frame_service_server.h"
#include "temp_socket_path.h"
#include "uds_client.h"
#include <cerrno>
#include <chrono>
#include <mutex>
#include <string>
#include <thread>
#include <unistd.h>
#include <vector>

using aico::CapturedFrame;
using aico::FrameCaptureManager;
using aico::FrameCaptureManagerOptions;
using aico::FrameCaptureSource;
using aico::FrameMetadata;
using aico::FrameResult;
using aico::FrameServiceClient;
using aico::FrameServiceServer;
using aico::FrameServiceStatus;
using aico::HealthResult;
using test_support::TempSocketPath;

namespace aico {
void reset_jpeg_encoder_stub();
int jpeg_encoder_stub_prepare_count();
int jpeg_encoder_stub_warmup_count();
int jpeg_encoder_stub_cancel_count();
uint32_t jpeg_encoder_stub_last_warmup_width();
uint32_t jpeg_encoder_stub_last_warmup_height();
}

namespace {

FrameMetadata metadata(uint64_t ts) {
    FrameMetadata meta;
    meta.capture_ts_ns = ts;
    meta.width = 1;
    meta.height = 1;
    meta.pixel_format = "uyvy";
    meta.stride = 2;
    return meta;
}

CapturedFrame nv12_frame(uint64_t ts, uint32_t width, uint32_t height) {
    CapturedFrame frame;
    frame.metadata.capture_ts_ns = ts;
    frame.metadata.width = width;
    frame.metadata.height = height;
    frame.metadata.pixel_format = "nv12";
    frame.metadata.stride = width;
    frame.metadata.bytes = static_cast<uint64_t>(width) * height * 3U / 2U;
    frame.data.assign(static_cast<size_t>(frame.metadata.bytes), 0x80);
    return frame;
}

struct ServerStopGuard {
    FrameServiceServer& server;
    ~ServerStopGuard() { server.stop(); }
};

class FakeCaptureSource : public FrameCaptureSource {
public:
    std::vector<CapturedFrame> frames;
    int open_failures_remaining = 0;
    int fail_after = -1;
    bool repeat_last = false;
    int open_count = 0;
    int close_count = 0;
    int pause_count = 0;
    int resume_count = 0;
    int discard_count = 0;
    int capture_delay_ms = 0;
    bool pause_failure = false;
    bool rearm_timeout = false;
    bool resume_failure = false;
    std::atomic<bool> timestamp_repeats{false};

    bool open(const WaitForSignal&) override {
        std::lock_guard<std::mutex> lock(mutex_);
        ++open_count;
        if (open_failures_remaining > 0) {
            --open_failures_remaining;
            return false;
        }
        return true;
    }

    bool pause() override {
        std::lock_guard<std::mutex> lock(mutex_);
        ++pause_count;
        if (pause_failure) {
            pause_failure = false;
            return false;
        }
        return true;
    }

    bool pause_for_rearm() override {
        return rearm_timeout && pause();
    }

    bool resume(const WaitForSignal&) override {
        std::lock_guard<std::mutex> lock(mutex_);
        ++resume_count;
        if (resume_failure) {
            resume_failure = false;
            return false;
        }
        return true;
    }

    bool capture(CapturedFrame* frame) override {
        if (capture_delay_ms > 0) {
            std::this_thread::sleep_for(std::chrono::milliseconds(capture_delay_ms));
        }
        std::lock_guard<std::mutex> lock(mutex_);
        if (fail_after >= 0 && captures_ == fail_after) {
            fail_after = -1;
            errno = rearm_timeout ? ETIMEDOUT : EIO;
            return false;
        }
        if (frames.empty()) {
            if (repeat_last && has_last_) {
                *frame = last_;
                if (timestamp_repeats) {
                    struct timespec ts;
                    clock_gettime(CLOCK_MONOTONIC, &ts);
                    frame->metadata.capture_ts_ns = static_cast<uint64_t>(ts.tv_sec) * 1000000000ULL + ts.tv_nsec;
                }
                ++captures_;
                return true;
            }
            return false;
        }
        *frame = frames.front();
        last_ = *frame;
        has_last_ = true;
        frames.erase(frames.begin());
        ++captures_;
        return true;
    }

    bool discard() override {
        std::lock_guard<std::mutex> lock(mutex_);
        ++discard_count;
        return true;
    }

    bool close() override {
        std::lock_guard<std::mutex> lock(mutex_);
        ++close_count;
        return true;
    }

    void fail_next_capture() {
        std::lock_guard<std::mutex> lock(mutex_);
        fail_after = captures_;
    }

    int capture_count() {
        std::lock_guard<std::mutex> lock(mutex_);
        return captures_;
    }

    int opened_count() {
        std::lock_guard<std::mutex> lock(mutex_);
        return open_count;
    }

    int paused_count() {
        std::lock_guard<std::mutex> lock(mutex_);
        return pause_count;
    }

    int resumed_count() {
        std::lock_guard<std::mutex> lock(mutex_);
        return resume_count;
    }

    int discarded_count() {
        std::lock_guard<std::mutex> lock(mutex_);
        return discard_count;
    }

private:
    int captures_ = 0;
    bool has_last_ = false;
    CapturedFrame last_;
    std::mutex mutex_;
};

bool wait_for_latest(FrameServiceClient* client, uint64_t since_seq, FrameResult* out) {
    for (int i = 0; i < 50; ++i) {
        if (client->latest_frame(since_seq, 0, out) == FrameServiceStatus::OK) {
            return true;
        }
        std::this_thread::sleep_for(std::chrono::milliseconds(10));
    }
    return false;
}

void connect_on_demand_capture(FrameServiceServer* server, FrameCaptureManager* manager) {
    server->set_stream_handler([manager](bool enabled) { manager->set_streaming(enabled); });
    server->set_capture_handler(
        [manager](uint32_t timeout_ms, FrameMetadata* meta, std::vector<uint8_t>* data) {
            CapturedFrame frame;
            FrameServiceStatus status = manager->capture(timeout_ms, &frame);
            if (status == FrameServiceStatus::OK) {
                *meta = frame.metadata;
                *data = std::move(frame.data);
            }
            return status;
        });
}

bool wait_for_latest_ts(FrameServiceClient* client, uint64_t capture_ts_ns, FrameResult* out) {
    for (int i = 0; i < 50; ++i) {
        if (client->latest_frame(0, 0, out) == FrameServiceStatus::OK &&
            out->metadata.capture_ts_ns == capture_ts_ns) {
            return true;
        }
        std::this_thread::sleep_for(std::chrono::milliseconds(10));
    }
    return false;
}

bool wait_for_health_failure(FrameServiceClient* client, HealthResult* out) {
    for (int i = 0; i < 50; ++i) {
        if (client->health(out) == FrameServiceStatus::OK && out->consecutive_failures > 0) {
            return true;
        }
        std::this_thread::sleep_for(std::chrono::milliseconds(10));
    }
    return false;
}

bool wait_for_warmup_count(int expected) {
    for (int i = 0; i < 100; ++i) {
        if (aico::jpeg_encoder_stub_warmup_count() >= expected) {
            return true;
        }
        std::this_thread::sleep_for(std::chrono::milliseconds(2));
    }
    return false;
}

}

TEST_CASE("FrameCaptureManager logs request and capture operation boundaries") {
    FILE* output = tmpfile();
    REQUIRE(output != NULL);
    aico::set_log_service("frame_service");
    aico::set_log_output(output);

    FrameServiceServer server("/tmp/aico_frame_logging_unused.sock", 4);
    FakeCaptureSource source;
    source.frames.push_back(CapturedFrame{metadata(1), std::vector<uint8_t>{1, 2}});
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1;
    options.recovery_max_backoff_ms = 1;
    options.recovery_idle_max_backoff_ms = 1;
    FrameCaptureManager manager(&source, &server, options);

    REQUIRE(manager.start());
    CapturedFrame captured;
    CHECK(manager.capture(1000, &captured) == FrameServiceStatus::OK);
    manager.stop();

    fflush(output);
    REQUIRE(fseek(output, 0, SEEK_SET) == 0);
    std::string log;
    char buffer[4096];
    size_t bytes = 0;
    while ((bytes = fread(buffer, 1, sizeof(buffer), output)) > 0) {
        log.append(buffer, bytes);
    }

    CHECK(log.find("[frame_service][capture] source_open_started ") != std::string::npos);
    CHECK(log.find("[frame_service][capture] worker_idle ") != std::string::npos);
    CHECK(log.find("[frame_service][capture] request_queued ") != std::string::npos);
    CHECK(log.find("[frame_service][capture] frame_read_started ") != std::string::npos);
    CHECK(log.find("[frame_service][capture] cycle_completed ") != std::string::npos);
    CHECK(log.find("frame_read_ms=") != std::string::npos);
    CHECK(log.find("generation=1") != std::string::npos);

    aico::set_log_output(NULL);
    aico::set_log_service("unknown");
    fclose(output);
}

TEST_CASE("FrameCaptureManager warms NV12 once across same-layout recovery") {
    aico::reset_jpeg_encoder_stub();
    FrameServiceServer server("/tmp/aico_frame_warmup_unused.sock", 4);
    FakeCaptureSource source;
    source.repeat_last = true;
    source.capture_delay_ms = 2;
    source.frames.push_back(nv12_frame(1, 2, 2));
    source.frames.push_back(nv12_frame(2, 2, 2));
    source.fail_after = 1;
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1;
    options.recovery_max_backoff_ms = 1;
    FrameCaptureManager manager(&source, &server, options);
    REQUIRE(manager.start());
    CapturedFrame captured;
    REQUIRE(manager.capture(1000, &captured) == FrameServiceStatus::OK);
    REQUIRE(wait_for_warmup_count(1));
    CHECK(manager.capture(1000, &captured) == FrameServiceStatus::SERVICE_RECOVERING);
    bool recovered = false;
    for (int i = 0; i < 20 && !recovered; ++i) {
        recovered = manager.capture(1000, &captured) == FrameServiceStatus::OK;
    }
    CHECK(recovered);
    manager.stop();

    CHECK(aico::jpeg_encoder_stub_prepare_count() == 1);
    CHECK(aico::jpeg_encoder_stub_warmup_count() == 1);
    CHECK(aico::jpeg_encoder_stub_cancel_count() == 0);
    CHECK(aico::jpeg_encoder_stub_last_warmup_width() == 2);
    CHECK(aico::jpeg_encoder_stub_last_warmup_height() == 2);
}

TEST_CASE("FrameCaptureManager skips JPEG warmup for non-NV12 frames") {
    aico::reset_jpeg_encoder_stub();
    FrameServiceServer server("/tmp/aico_frame_warmup_uyvy_unused.sock", 4);
    FakeCaptureSource source;
    source.repeat_last = true;
    source.capture_delay_ms = 2;
    source.frames.push_back(CapturedFrame{metadata(2), std::vector<uint8_t>{1, 2}});
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1;
    options.recovery_max_backoff_ms = 1;
    FrameCaptureManager manager(&source, &server, options);
    REQUIRE(manager.start());
    CapturedFrame captured;
    REQUIRE(manager.capture(1000, &captured) == FrameServiceStatus::OK);
    manager.stop();

    CHECK(aico::jpeg_encoder_stub_prepare_count() == 0);
    CHECK(aico::jpeg_encoder_stub_warmup_count() == 0);
}

TEST_CASE("FrameCaptureManager rewarms JPEG after NV12 resolution changes") {
    aico::reset_jpeg_encoder_stub();
    FrameServiceServer server("/tmp/aico_frame_rewarm_unused.sock", 4);
    FakeCaptureSource source;
    source.repeat_last = true;
    source.capture_delay_ms = 2;
    source.frames.push_back(nv12_frame(3, 2, 2));
    source.frames.push_back(nv12_frame(4, 4, 2));
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1;
    options.recovery_max_backoff_ms = 1;
    FrameCaptureManager manager(&source, &server, options);
    REQUIRE(manager.start());
    CapturedFrame captured;
    REQUIRE(manager.capture(1000, &captured) == FrameServiceStatus::OK);
    REQUIRE(wait_for_warmup_count(1));
    REQUIRE(manager.capture(1000, &captured) == FrameServiceStatus::OK);
    REQUIRE(wait_for_warmup_count(2));
    manager.stop();

    CHECK(aico::jpeg_encoder_stub_prepare_count() == 2);
    CHECK(aico::jpeg_encoder_stub_warmup_count() == 2);
    CHECK(aico::jpeg_encoder_stub_last_warmup_width() == 4);
    CHECK(aico::jpeg_encoder_stub_last_warmup_height() == 2);
}

TEST_CASE("FrameCaptureManager stays paused while idle and captures once per request") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FakeCaptureSource source;
    source.repeat_last = true;
    source.frames.push_back(CapturedFrame{metadata(10), std::vector<uint8_t>{1, 2}});
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1;
    options.recovery_max_backoff_ms = 1;
    options.warmup_frames = 3;
    FrameCaptureManager manager(&source, &server, options);
    connect_on_demand_capture(&server, &manager);
    REQUIRE(manager.start());

    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    CHECK(source.opened_count() == 0);
    CHECK(source.capture_count() == 0);
    CHECK(source.resumed_count() == 0);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    REQUIRE(client.latest_frame(0, 0, &frame) == FrameServiceStatus::OK);
    CHECK(frame.metadata.capture_ts_ns == 10);
    CHECK(frame.data == std::vector<uint8_t>{1, 2});
    const uint64_t first_seq = frame.metadata.seq;

    REQUIRE(client.latest_frame(first_seq, 0, &frame) == FrameServiceStatus::OK);
    CHECK(frame.metadata.seq > first_seq);
    CHECK(source.capture_count() == 2);
    CHECK(source.opened_count() == 1);
    CHECK(source.resumed_count() == 1);
    CHECK(source.discarded_count() == 6);
    CHECK(source.paused_count() == 2);

    HealthResult health;
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.latest_seq == frame.metadata.seq);
    CHECK(health.ring_buffer_size == 0);
    CHECK(health.ring_buffer_used == 0);

    manager.stop();
    server.stop();
}

TEST_CASE("health and idle restarts never probe HDMI, even after a failed one-shot request") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FakeCaptureSource source;
    source.repeat_last = true;
    source.open_failures_remaining = 1;
    source.frames.push_back(CapturedFrame{metadata(10), std::vector<uint8_t>{1, 2}});
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1;
    options.recovery_max_backoff_ms = 1;
    options.recovery_idle_max_backoff_ms = 1;
    FrameCaptureManager manager(&source, &server, options);
    connect_on_demand_capture(&server, &manager);
    REQUIRE(manager.start());
    manager.request_restart();
    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.state == "RUNNING");
    CHECK(health.capture_mode == "on_demand");
    CHECK(health.latest_seq == 0);
    CHECK(source.opened_count() == 0);

    FrameResult frame;
    REQUIRE(client.latest_frame(0, 0, &frame) == FrameServiceStatus::SERVICE_RECOVERING);
    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    CHECK(source.opened_count() == 1);
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.state == "RUNNING");
    CHECK(health.consecutive_failures == 1);
    REQUIRE(client.latest_frame(0, 0, &frame) == FrameServiceStatus::OK);
    CHECK(frame.data == std::vector<uint8_t>{1, 2});

    manager.stop();
    server.stop();
}

TEST_CASE("FrameCaptureManager reopens source after capture failure") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FakeCaptureSource source;
    source.frames.push_back(CapturedFrame{metadata(30), std::vector<uint8_t>{5, 6}});
    source.fail_after = 0;
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1;
    options.recovery_max_backoff_ms = 1;
    FrameCaptureManager manager(&source, &server, options);
    connect_on_demand_capture(&server, &manager);
    REQUIRE(manager.start());

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    CHECK(client.latest_frame(0, 0, &frame) == FrameServiceStatus::SERVICE_RECOVERING);
    REQUIRE(wait_for_latest_ts(&client, 30, &frame));
    CHECK(frame.metadata.capture_ts_ns == 30);
    CHECK(source.opened_count() >= 2);
    CHECK(source.close_count >= 1);

    manager.stop();
    server.stop();
}

TEST_CASE("capture cleanup retries without opening a new stream while idle") {
    class PendingClose : public FakeCaptureSource {
    public:
        std::atomic<int> attempts{0};
        bool close() override { return ++attempts > 1; }
    } source;
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    source.open_failures_remaining = 1;
    FrameCaptureManager manager(&source, &server, {});
    REQUIRE(manager.start());
    CapturedFrame frame;
    REQUIRE(manager.capture(1000, &frame) == FrameServiceStatus::SERVICE_RECOVERING);
    for (int i = 0; i < 200 && source.attempts < 2; ++i) {
        std::this_thread::sleep_for(std::chrono::milliseconds(10));
    }
    CHECK(source.attempts == 2);
    CHECK(source.opened_count() == 1);
    manager.stop();
}

TEST_CASE("capture session owns continuous capture without a video client until disconnect") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    FakeCaptureSource source;
    source.repeat_last = true;
    source.capture_delay_ms = 5;
    source.frames.push_back(CapturedFrame{metadata(20), std::vector<uint8_t>{3, 4}});
    FrameCaptureManagerOptions options;
    options.warmup_frames = 2;
    FrameCaptureManager manager(&source, &server, options);
    ServerStopGuard stop_server{server};
    connect_on_demand_capture(&server, &manager);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    REQUIRE(manager.start());

    const int session = aico::uds_connect(socket_path.path);
    REQUIRE(session >= 0);
    REQUIRE(aico::write_uds_message(session, R"({"method":"capture_session"})", {}) == FrameServiceStatus::OK);
    aico::UdsMessage response;
    REQUIRE(aico::read_uds_message(session, &response) == FrameServiceStatus::OK);
    REQUIRE(response.header_json.find("\"status\":\"OK\"") != std::string::npos);
    for (int i = 0; i < 100 && source.capture_count() < 2; ++i)
        std::this_thread::sleep_for(std::chrono::milliseconds(5));
    CHECK(source.capture_count() >= 2);
    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.active_video_streams == 0);
    CHECK(health.active_capture_sessions == 1);
    FrameResult frame;
    REQUIRE(client.latest_frame(0, 0, &frame) == FrameServiceStatus::OK);
    const uint64_t first_seq = frame.metadata.seq;
    REQUIRE(client.latest_frame(first_seq, 0, &frame) == FrameServiceStatus::OK);
    CHECK(frame.metadata.seq > first_seq);
    CHECK(source.discarded_count() == 2);
    CHECK(source.resumed_count() == 0);
    CHECK(source.paused_count() == 0);

    // The fake keeps publishing a pre-request timestamp. A post-action
    // screenshot must not accept it just because its sequence advanced.
    REQUIRE(aico::uds_request_once(socket_path.path,
        R"({"method":"latest_frame","fresh":true,"timeout_ms":50})", {}, &response) == FrameServiceStatus::OK);
    CHECK(response.header_json.find("\"status\":\"TIMEOUT\"") != std::string::npos);
    source.timestamp_repeats = true;
    REQUIRE(aico::uds_request_once(socket_path.path,
        R"({"method":"latest_frame","fresh":true,"timeout_ms":1000})", {}, &response) == FrameServiceStatus::OK);
    CHECK(response.payload == frame.data);
    CHECK(source.resumed_count() == 0);
    SUBCASE("ending a User Agent session does not stop an independent video subscriber") {
        aico::VideoStreamOptions video;
        video.format = "raw";
        aico::FrameVideoStream stream;
        REQUIRE(stream.open(socket_path.path.c_str(), video) == FrameServiceStatus::OK);
        REQUIRE(stream.read_frame(&frame) == FrameServiceStatus::OK);
        ::close(session);
        for (int i = 0; i < 100 && server.has_capture_sessions(); ++i)
            std::this_thread::sleep_for(std::chrono::milliseconds(5));
        CHECK_FALSE(server.has_capture_sessions());
        REQUIRE(stream.read_frame(&frame) == FrameServiceStatus::OK);
        CHECK(source.paused_count() == 0);
    }
    SUBCASE("Agent disconnects without an explicit stop") {
        ::close(session);
    }
    for (int i = 0; i < 100 && source.paused_count() < 1; ++i)
        std::this_thread::sleep_for(std::chrono::milliseconds(5));
    CHECK(source.paused_count() == 1);
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.active_capture_sessions == 0);
    REQUIRE(client.latest_frame(0, 1000, &frame) == FrameServiceStatus::OK);
    CHECK(source.resumed_count() == 1);
    CHECK(source.paused_count() == 2);

    manager.stop();
    server.stop();
}

TEST_CASE("fresh session screenshot waits for HDMI recovery without reusing the last frame") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 1);
    FakeCaptureSource source;
    source.open_failures_remaining = 1;
    source.frames.push_back(nv12_frame(100, 4, 2));
    source.repeat_last = true;
    source.timestamp_repeats = true;
    source.capture_delay_ms = 10;
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 150;
    FrameCaptureManager manager(&source, &server, options);
    ServerStopGuard stop_server{server};
    connect_on_demand_capture(&server, &manager);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    REQUIRE(manager.start());
    const int session = aico::uds_connect(socket_path.path);
    REQUIRE(session >= 0);
    REQUIRE(aico::write_uds_message(session, R"({"method":"capture_session"})", {}) == FrameServiceStatus::OK);
    aico::UdsMessage response;
    REQUIRE(aico::read_uds_message(session, &response) == FrameServiceStatus::OK);
    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;
    REQUIRE(wait_for_health_failure(&client, &health));
    REQUIRE(health.state == "RECOVERING");
    REQUIRE(aico::uds_request_once(socket_path.path,
        R"({"method":"latest_frame","fresh":true,"timeout_ms":1000})", {}, &response) == FrameServiceStatus::OK);
    CHECK(response.payload == nv12_frame(100, 4, 2).data);
    CHECK(response.header_json.find("\"capture_ts_ns\":\"100\"") == std::string::npos);
    CHECK(source.opened_count() == 2);
    ::close(session);
}

TEST_CASE("FrameCaptureManager stop interrupts recovery backoff promptly") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FakeCaptureSource source;
    source.open_failures_remaining = 100;
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1000;
    options.recovery_max_backoff_ms = 1000;
    FrameCaptureManager manager(&source, &server, options);
    REQUIRE(manager.start());
    manager.set_streaming(true);
    std::this_thread::sleep_for(std::chrono::milliseconds(50));

    auto start = std::chrono::steady_clock::now();
    manager.stop();
    auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
        std::chrono::steady_clock::now() - start).count();

    CHECK(elapsed < 250);
    server.stop();
}

TEST_CASE("FrameCaptureManager slows retries before the first valid frame") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FakeCaptureSource source;
    source.open_failures_remaining = 100;
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 10;
    options.recovery_max_backoff_ms = 10;
    options.recovery_idle_max_backoff_ms = 160;
    FrameCaptureManager manager(&source, &server, options);
    REQUIRE(manager.start());
    manager.set_streaming(true);

    std::this_thread::sleep_for(std::chrono::milliseconds(400));
    manager.set_streaming(false);
    std::this_thread::sleep_for(std::chrono::milliseconds(20));
    const int idle_opens = source.opened_count();
    std::this_thread::sleep_for(std::chrono::milliseconds(200));
    CHECK(source.opened_count() == idle_opens);
    manager.stop();

    CHECK(source.opened_count() >= 2);
    CHECK(source.opened_count() <= 12);
    server.stop();
}

TEST_CASE("FrameCaptureManager restart interrupts an active HDMI backoff") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FakeCaptureSource source;
    source.open_failures_remaining = 100;
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 5000;
    options.recovery_max_backoff_ms = 5000;
    options.recovery_idle_max_backoff_ms = 5000;
    FrameCaptureManager manager(&source, &server, options);
    REQUIRE(manager.start());
    manager.set_streaming(true);

    int opens_before = 0;
    for (int i = 0; i < 100 && opens_before == 0; ++i) {
        opens_before = source.opened_count();
        if (opens_before == 0) {
            std::this_thread::sleep_for(std::chrono::milliseconds(10));
        }
    }
    REQUIRE(opens_before >= 1);

    manager.request_restart();
    bool reopened = false;
    for (int i = 0; i < 50 && !reopened; ++i) {
        reopened = source.opened_count() > opens_before;
        if (!reopened) {
            std::this_thread::sleep_for(std::chrono::milliseconds(10));
        }
    }
    CHECK(reopened);

    manager.stop();
    server.stop();
}

TEST_CASE("FrameCaptureManager publishes failure and copy latency health metrics") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FakeCaptureSource source;
    source.open_failures_remaining = 1;
    source.repeat_last = true;
    source.frames.push_back(CapturedFrame{metadata(40), std::vector<uint8_t>{7, 8}});
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 100;
    options.recovery_max_backoff_ms = 100;
    FrameCaptureManager manager(&source, &server, options);
    connect_on_demand_capture(&server, &manager);
    REQUIRE(manager.start());

    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;
    FrameResult frame;
    REQUIRE(client.latest_frame(0, 1000, &frame) == FrameServiceStatus::SERVICE_RECOVERING);
    REQUIRE(wait_for_health_failure(&client, &health));
    CHECK(health.consecutive_failures == 1);
    CHECK(health.last_error == "open failed");
    CHECK(health.last_recovery_ts > 0);

    REQUIRE(wait_for_latest_ts(&client, 40, &frame));
    manager.stop();
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.consecutive_failures == 0);
    CHECK(health.last_error == "open failed");
    CHECK(health.last_recovery_ts > 0);
    CHECK(health.ring_buffer_used == 0);

    server.stop();
}

TEST_CASE("FrameCaptureManager honors a bounded on-demand request timeout") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FakeCaptureSource source;
    source.repeat_last = true;
    source.capture_delay_ms = 150;
    source.frames.push_back(CapturedFrame{metadata(50), std::vector<uint8_t>{1, 2}});
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 1;
    options.recovery_max_backoff_ms = 1;
    options.request_timeout_ms = 1000;
    FrameCaptureManager manager(&source, &server, options);
    connect_on_demand_capture(&server, &manager);
    REQUIRE(manager.start());

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    CHECK(client.latest_frame(0, 50, &frame) == FrameServiceStatus::TIMEOUT);
    REQUIRE(client.latest_frame(0, 1000, &frame) == FrameServiceStatus::OK);
    CHECK(frame.metadata.capture_ts_ns == 50);

    manager.stop();
    server.stop();
}

TEST_CASE("video-only teardown remains watched after disconnect and idle never looks stalled") {
    using Watchdog = aico::FrameCaptureWatchdog;
    using namespace std::chrono;
    class SlowPause : public FakeCaptureSource {
    public:
        std::atomic<bool> pausing{false};
        std::atomic<bool> resume_pause{false};
        bool pause() override {
            pausing = true;
            const auto end = steady_clock::now() + seconds(3);
            while (!resume_pause && steady_clock::now() < end)
                std::this_thread::sleep_for(milliseconds(1));
            return FakeCaptureSource::pause();
        }
    } source;
    source.frames.push_back(CapturedFrame{metadata(10), {1, 2}});
    source.repeat_last = true;
    source.capture_delay_ms = 2;
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 1);
    FrameCaptureManager manager(&source, &server, {});
    ServerStopGuard stop_server{server};
    connect_on_demand_capture(&server, &manager);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    REQUIRE(manager.start());
    auto& watchdog = server.capture_watchdog();
    CHECK(watchdog.status(steady_clock::now() + hours(1)) == Watchdog::Status::Healthy);
    aico::VideoStreamOptions options;
    options.format = "raw";
    aico::FrameVideoStream stream;
    REQUIRE(stream.open(socket_path.path.c_str(), options) == FrameServiceStatus::OK);
    FrameResult frame;
    REQUIRE(stream.read_frame(&frame) == FrameServiceStatus::OK);
    stream.close();
    for (int i = 0; i < 200 && !source.pausing; ++i)
        std::this_thread::sleep_for(milliseconds(5));
    REQUIRE(source.pausing);
    const auto now = steady_clock::now();
    CHECK(watchdog.status(now + seconds(11)) == Watchdog::Status::Healthy);
    CHECK(watchdog.status(now + seconds(16)) == Watchdog::Status::Stalled);
    CHECK(watchdog.status(now + seconds(31)) == Watchdog::Status::Restart);

    // Backdate the outstanding operation instead of sleeping for 15 seconds.
    watchdog.progress(now - seconds(16));
    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.active_video_streams == 0);
    CHECK(health.active_capture_sessions == 0);
    CHECK(health.state == "STALLED");
    source.resume_pause = true;
    REQUIRE(client.latest_frame(0, 1000, &frame) == FrameServiceStatus::OK);
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.state == "RUNNING");
    for (int i = 0; i < 100 && watchdog.status(steady_clock::now() + hours(1)) != Watchdog::Status::Healthy; ++i)
        std::this_thread::sleep_for(milliseconds(5));
    CHECK(watchdog.status(steady_clock::now() + hours(1)) == Watchdog::Status::Healthy);
}

TEST_CASE("video subscribers share continuous capture and screenshots then restore idle policy") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    FakeCaptureSource source;
    source.frames.push_back(nv12_frame(100, 4, 2));
    source.repeat_last = true;
    source.capture_delay_ms = 10;
    FrameCaptureManagerOptions options;
    options.warmup_frames = 2;
    FrameCaptureManager manager(&source, &server, options);
    ServerStopGuard stop_server{server};
    connect_on_demand_capture(&server, &manager);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    REQUIRE(manager.start());
    aico::VideoStreamOptions stream_options;
    stream_options.format = "raw";
    stream_options.fps = 60;
    aico::FrameVideoStream first;
    REQUIRE(first.open(socket_path.path.c_str(), stream_options) == FrameServiceStatus::OK);
    FrameResult frame;
    REQUIRE(first.read_frame(&frame) == FrameServiceStatus::OK);
    const uint64_t first_seq = frame.metadata.seq;
    REQUIRE(first.read_frame(&frame) == FrameServiceStatus::OK);
    CHECK(frame.metadata.seq > first_seq);
    CHECK(frame.data == nv12_frame(100, 4, 2).data);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult screenshot;
    REQUIRE(client.latest_frame(0, 1000, &screenshot) == FrameServiceStatus::OK);
    CHECK(screenshot.metadata.seq >= frame.metadata.seq);
    CHECK(screenshot.data == frame.data);
    // Raw screenshots still support the existing crop parameters while video
    // owns the capture channel.
    aico::UdsMessage cropped;
    REQUIRE(aico::uds_request_once(socket_path.path,
        R"({"method":"latest_frame","format":"raw","crop_black":true,"minimal_width":2})",
        {}, &cropped) == FrameServiceStatus::OK);
    CHECK(cropped.payload.size() == 6);
    CHECK(source.resumed_count() == 0);
    CHECK(source.paused_count() == 0);
    CHECK(source.discarded_count() == 2);

    aico::FrameVideoStream second;
    REQUIRE(second.open(socket_path.path.c_str(), stream_options) == FrameServiceStatus::OK);
    REQUIRE(second.read_frame(&frame) == FrameServiceStatus::OK);
    HealthResult health;
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.active_video_streams == 2);
    first.close();
    for (int i = 0; i < 100; ++i) {
        REQUIRE(client.health(&health) == FrameServiceStatus::OK);
        if (health.active_video_streams == 1) break;
        std::this_thread::sleep_for(std::chrono::milliseconds(10));
    }
    CHECK(health.active_video_streams == 1);
    REQUIRE(second.read_frame(&frame) == FrameServiceStatus::OK);
    second.close();
    for (int i = 0; i < 100; ++i) {
        REQUIRE(client.health(&health) == FrameServiceStatus::OK);
        if (health.active_video_streams == 0 && source.paused_count() == 1) break;
        std::this_thread::sleep_for(std::chrono::milliseconds(10));
    }
    CHECK(health.active_video_streams == 0);
    std::this_thread::sleep_for(std::chrono::milliseconds(20));
    const int captures = source.capture_count();
    std::this_thread::sleep_for(std::chrono::milliseconds(40));
    CHECK(source.capture_count() == captures);
    REQUIRE(client.latest_frame(0, 1000, &screenshot) == FrameServiceStatus::OK);
    CHECK(screenshot.metadata.seq > frame.metadata.seq);
    CHECK(source.resumed_count() == 1);
    CHECK(source.paused_count() == 2);
    manager.stop();
    server.stop();
}

TEST_CASE("video survives a same-mode timeout but terminates for a full reopen") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 1);
    FakeCaptureSource source;
    source.frames.push_back(nv12_frame(100, 4, 2));
    source.repeat_last = true;
    source.capture_delay_ms = 10;
    SUBCASE("receiver regained lock") { source.rearm_timeout = true; }
    SUBCASE("unrecoverable failure") {}
    FrameCaptureManagerOptions options;
    options.recovery_initial_backoff_ms = 200;
    options.recovery_max_backoff_ms = 200;
    FrameCaptureManager manager(&source, &server, options);
    ServerStopGuard stop_server{server};
    connect_on_demand_capture(&server, &manager);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    REQUIRE(manager.start());
    aico::VideoStreamOptions stream_options;
    stream_options.format = "raw";
    aico::FrameVideoStream stream;
    REQUIRE(stream.open(socket_path.path.c_str(), stream_options) == FrameServiceStatus::OK);
    FrameResult frame;
    REQUIRE(stream.read_frame(&frame) == FrameServiceStatus::OK);
    source.fail_next_capture();
    if (source.rearm_timeout) {
        const uint64_t seq = frame.metadata.seq;
        for (int i = 0; i < 5 && !source.resumed_count(); ++i)
            REQUIRE(stream.read_frame(&frame) == FrameServiceStatus::OK);
        CHECK(source.resumed_count() == 1);
        REQUIRE(stream.read_frame(&frame) == FrameServiceStatus::OK);
        CHECK(frame.metadata.seq > seq);
        CHECK(source.opened_count() == 1);
        return;
    }
    FrameServiceStatus failure = FrameServiceStatus::OK;
    for (int i = 0; i < 10 && failure == FrameServiceStatus::OK; ++i) failure = stream.read_frame(&frame);
    CHECK(failure == FrameServiceStatus::SERVICE_RECOVERING);
    CHECK(stream.read_frame(&frame) == FrameServiceStatus::TRANSPORT_ERROR);
    FrameServiceClient client(socket_path.path.c_str());
    REQUIRE(client.latest_frame(0, 1000, &frame) == FrameServiceStatus::OK);
    CHECK(frame.data == nv12_frame(100, 4, 2).data);
    manager.stop();
    server.stop();
}
