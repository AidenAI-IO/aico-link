#include "doctest.h"
#include "aico_log.h"
#include "frame_ipc.h"
#include "frame_jpeg_encoder.h"
#include "ui_grounding/grounding_jpeg.h"
#include "frame_processing.h"
#include "frame_service_client.h"
#include "frame_service_server.h"
#include "frame_video_encoder.h"
#include "cJSON/cJSON.h"
#include "temp_socket_path.h"
#include "uds_client.h"
#include <atomic>
#include <chrono>
#include <cstring>
#include <string>
#include <sys/select.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <thread>
#include <unistd.h>
#include <vector>

using aico::FrameMetadata;
using aico::FrameListResult;
using aico::FrameResult;
using aico::FrameServiceClient;
using aico::FrameServiceServer;
using aico::FrameServiceStatus;
using aico::HealthResult;
using test_support::TempSocketPath;

namespace {

FrameMetadata metadata(uint32_t width, uint32_t height, const char* format, uint64_t ts) {
    FrameMetadata meta;
    meta.capture_ts_ns = ts;
    meta.width = width;
    meta.height = height;
    meta.pixel_format = format;
    meta.stride = width * 2;
    return meta;
}

uint64_t monotonic_ns() {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return static_cast<uint64_t>(ts.tv_sec) * 1000000000ULL + static_cast<uint64_t>(ts.tv_nsec);
}

std::vector<uint8_t> payload(std::initializer_list<uint8_t> values) {
    return std::vector<uint8_t>(values);
}

struct ScopedClient {
    int fd;
    explicit ScopedClient(int value) : fd(value) {}
    ~ScopedClient() { close(); }
    operator int() const { return fd; }
    void close() { if (fd >= 0) ::close(fd); fd = -1; }
};

int connect_raw_client(const std::string& path) {
    int fd = ::socket(AF_UNIX, SOCK_STREAM, 0);
    REQUIRE(fd >= 0);
    struct sockaddr_un addr;
    memset(&addr, 0, sizeof(addr));
    addr.sun_family = AF_UNIX;
    strncpy(addr.sun_path, path.c_str(), sizeof(addr.sun_path) - 1);
    REQUIRE(::connect(fd, reinterpret_cast<struct sockaddr*>(&addr), sizeof(addr)) == 0);
    return fd;
}

void read_exact_or_fail(int fd, uint8_t* data, size_t len) {
    while (len > 0) {
        ssize_t got = ::read(fd, data, len);
        REQUIRE(got > 0);
        data += got;
        len -= static_cast<size_t>(got);
    }
}

void request_latest_frame_raw(int fd) {
    REQUIRE(aico::write_frame_message(fd,
                                       "{\"type\":\"request\",\"method\":\"latest_frame\",\"since_seq\":\"0\",\"timeout_ms\":0}",
                                       std::vector<uint8_t>()) == FrameServiceStatus::OK);
}

void request_health_raw(int fd) {
    REQUIRE(aico::write_frame_message(fd,
                                       "{\"type\":\"request\",\"method\":\"health\"}",
                                       std::vector<uint8_t>()) == FrameServiceStatus::OK);
}

void read_response_header(int fd, aico::FrameWirePrefix* prefix) {
    uint8_t prefix_bytes[aico::kFrameWirePrefixSize];
    read_exact_or_fail(fd, prefix_bytes, sizeof(prefix_bytes));
    REQUIRE(aico::decode_frame_wire_prefix(prefix_bytes, sizeof(prefix_bytes), prefix));
    std::vector<uint8_t> header(prefix->header_len);
    read_exact_or_fail(fd, header.data(), header.size());
}

std::string read_response(int fd, std::vector<uint8_t>* payload_out) {
    aico::FrameWirePrefix prefix;
    uint8_t prefix_bytes[aico::kFrameWirePrefixSize];
    read_exact_or_fail(fd, prefix_bytes, sizeof(prefix_bytes));
    REQUIRE(aico::decode_frame_wire_prefix(prefix_bytes, sizeof(prefix_bytes), &prefix));
    std::vector<uint8_t> header(prefix.header_len);
    read_exact_or_fail(fd, header.data(), header.size());
    payload_out->resize(static_cast<size_t>(prefix.payload_len));
    if (!payload_out->empty()) {
        read_exact_or_fail(fd, payload_out->data(), payload_out->size());
    }
    return std::string(header.begin(), header.end());
}

bool fd_readable_within(int fd, uint32_t timeout_ms) {
    fd_set read_set;
    FD_ZERO(&read_set);
    FD_SET(fd, &read_set);
    struct timeval timeout;
    timeout.tv_sec = timeout_ms / 1000;
    timeout.tv_usec = (timeout_ms % 1000) * 1000;
    int ready = ::select(fd + 1, &read_set, nullptr, nullptr, &timeout);
    return ready > 0 && FD_ISSET(fd, &read_set);
}

}

TEST_CASE("FrameServiceServer serves health over UDS") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;

    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.state == "STARTING");
    CHECK(health.latest_seq == 0);
    CHECK(health.ring_buffer_size == 4);
    CHECK(health.ring_buffer_used == 0);

    server.stop();
}

TEST_CASE("FrameServiceServer renders only the supplied grounding JPEG without acquiring a frame") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 1);
    std::atomic<int> captures(0);
    server.set_capture_handler([&](uint32_t, FrameMetadata*, std::vector<uint8_t>*) {
        ++captures;
        return FrameServiceStatus::INTERNAL_ERROR;
    });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> white(32 * 32 * 3, 255), jpeg;
    REQUIRE(aico::encode_frame_to_jpeg_hw(white.data(), 32, 32, 80, &jpeg,
                                          nullptr, nullptr, nullptr, nullptr, 0, false));
    std::vector<uint8_t> request{0,0, 0,0, 16,0, 16,0, 240,0,0};
    request.insert(request.end(), jpeg.begin(), jpeg.end());
    const char* header = R"({"method":"render_grounding","width":32,"height":32,"rect_count":1})";
    bool valid = true;
    SUBCASE("red top-left quadrant") {}
    SUBCASE("off-screen fill") { request[4] = 33; valid = false; }
    SUBCASE("truncated list") { request.resize(10); valid = false; }
    SUBCASE("wrong dimensions") {
        header = R"({"method":"render_grounding","width":31,"height":32,"rect_count":1})";
        valid = false;
    }
    aico::UdsMessage response;
    REQUIRE(aico::uds_request_once(socket_path.path, header, request, &response) == FrameServiceStatus::OK);
    CHECK(captures == 0);
    if (valid) {
        std::unique_ptr<uint8_t, decltype(&free)> rgb(
            decode_grounding_jpeg(response.payload.data(), response.payload.size(), 32, 32), free);
        REQUIRE(rgb != nullptr);
        CHECK(rgb.get()[0] > 180);
        CHECK(rgb.get()[1] < 60);
        CHECK(rgb.get()[31 * 3 + 1] > 200);
    } else {
        CHECK(response.header_json.find("INTERNAL_ERROR") != std::string::npos);
        CHECK(response.payload.empty());
    }
    server.stop();
}

TEST_CASE("FrameServiceServer captures fresh frames on demand without filling the ring") {
    TempSocketPath socket_path;
    std::atomic<int> captures(0);
    FrameServiceServer server(socket_path.path.c_str(), 4);
    server.set_capture_handler(
        [&captures](uint32_t, FrameMetadata* meta, std::vector<uint8_t>* data) {
            std::this_thread::sleep_for(std::chrono::milliseconds(2));
            const int capture = ++captures;
            *meta = metadata(1, 1, "uyvy", static_cast<uint64_t>(capture) * 10);
            *data = payload({static_cast<uint8_t>(capture), 2});
            return FrameServiceStatus::OK;
        });
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult first;
    REQUIRE(client.latest_frame(0, 0, &first) == FrameServiceStatus::OK);
    CHECK(first.metadata.capture_ts_ns == 10);
    CHECK(first.data == payload({1, 2}));

    FrameResult second;
    REQUIRE(client.latest_frame(first.metadata.seq, 0, &second) == FrameServiceStatus::OK);
    CHECK(second.metadata.seq > first.metadata.seq);
    CHECK(second.metadata.capture_ts_ns == 20);
    CHECK(second.data == payload({2, 2}));
    CHECK(captures == 2);

    HealthResult health;
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.latest_seq == second.metadata.seq);
    CHECK(health.ring_buffer_size == 0);
    CHECK(health.ring_buffer_used == 0);
    CHECK(health.avg_capture_copy_latency_ms >= 2.0);

    FrameResult missing;
    CHECK(client.get_frame(second.metadata.seq, &missing) == FrameServiceStatus::FRAME_NOT_FOUND);
    FrameListResult frames;
    REQUIRE(client.list_frames(4, &frames) == FrameServiceStatus::OK);
    CHECK(frames.frames.empty());

    server.stop();
}

TEST_CASE("FrameServiceServer logs the caller and resolution of capture requests") {
    FILE* output = tmpfile();
    REQUIRE(output != NULL);
    aico::set_log_service("frame_service");
    aico::set_log_output(output);

    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    server.set_capture_handler(
        [](uint32_t, FrameMetadata* meta, std::vector<uint8_t>* data) {
            *meta = metadata(1, 1, "uyvy", 10);
            *data = payload({1, 2});
            return FrameServiceStatus::OK;
        });
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    REQUIRE(client.latest_frame(0, 0, &frame) == FrameServiceStatus::OK);
    server.stop();

    fflush(output);
    REQUIRE(fseek(output, 0, SEEK_SET) == 0);
    std::string log;
    char buffer[4096];
    size_t bytes = 0;
    while ((bytes = fread(buffer, 1, sizeof(buffer), output)) > 0) {
        log.append(buffer, bytes);
    }

    CHECK(log.find("[frame_service][server] capture_request_received ") != std::string::npos);
    CHECK(log.find("request_id=1") != std::string::npos);
    CHECK(log.find("peer_pid=") != std::string::npos);
#if defined(__linux__)
    CHECK(log.find("peer_pid=" + std::to_string(static_cast<long>(getpid()))) !=
          std::string::npos);
#endif
    CHECK(log.find("capture_mode=on_demand") != std::string::npos);
    CHECK(log.find("[frame_service][server] capture_request_resolved ") != std::string::npos);
    CHECK(log.find("status=OK") != std::string::npos);

    aico::set_log_output(NULL);
    aico::set_log_service("unknown");
    fclose(output);
}

TEST_CASE("FrameServiceServer health reports frame age and serve latency") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data = payload({1, 2});
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(1, 1, "uyvy", monotonic_ns() - 20ULL * 1000000ULL),
                                data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    REQUIRE(client.latest_frame(0, 0, &frame) == FrameServiceStatus::OK);

    HealthResult health;
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.latest_seq == seq);
    CHECK(health.frame_age_ms >= 1);
    CHECK(health.ring_buffer_used == 1);
    CHECK(health.avg_frame_serve_latency_ms > 0.0);

    server.stop();
}

TEST_CASE("FrameServiceServer health keeps frame sequence and age consistent during capture") {
    bool on_demand = false;
    SUBCASE("buffered capture") {}
    SUBCASE("on-demand capture") { on_demand = true; }
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    const uint64_t future_ts = monotonic_ns() + 60000000000ULL;
    uint64_t captures = 0;
    if (on_demand) {
        server.set_capture_handler([&](uint32_t, FrameMetadata* meta, std::vector<uint8_t>* data) {
            *meta = metadata(1, 1, "uyvy", ++captures % 2 ? future_ts : 1);
            *data = payload({1, 2});
            return FrameServiceStatus::OK;
        });
    }
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::atomic<bool> running(true), capture_failed(false);
    std::thread publisher([&]() {
        FrameServiceClient client(socket_path.path.c_str());
        const auto data = payload({1, 2});
        while (running) {
            FrameServiceStatus status;
            if (on_demand) {
                FrameResult frame;
                status = client.latest_frame(0, 0, &frame);
            } else {
                status = server.append_frame(metadata(1, 1, "uyvy", ++captures % 2 ? future_ts : 1),
                                               data.data(), data.size(), nullptr);
            }
            if (status != FrameServiceStatus::OK) {
                capture_failed = true;
                break;
            }
            std::this_thread::yield();
        }
    });
    FrameServiceClient client(socket_path.path.c_str());
    for (int i = 0; i < 200; ++i) {
        HealthResult health;
        const auto status = client.health(&health);
        CHECK(status == FrameServiceStatus::OK);
        if (status != FrameServiceStatus::OK) break;
        if (health.latest_seq == 0) continue;
        const bool matches = health.latest_seq % 2 ? health.frame_age_ms == 0
                                                  : health.frame_age_ms > 0;
        CHECK(matches);
        if (!matches) break;
    }
    running = false;
    publisher.join();
    CHECK_FALSE(capture_failed.load());
    CHECK(captures > 0);
    server.stop();
}

TEST_CASE("FrameServiceServer health emits numeric counters and string recovery timestamp") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);

    std::vector<uint8_t> data = payload({1, 2});
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(1, 1, "uyvy", monotonic_ns() - 20ULL * 1000000ULL),
                                data.data(), data.size(), &seq) == FrameServiceStatus::OK);
    server.record_recovery("recoverable", true);

    int fd = connect_raw_client(socket_path.path);
    request_health_raw(fd);

    aico::FrameIpcMessage response;
    REQUIRE(aico::read_frame_message(fd, &response) == FrameServiceStatus::OK);
    CHECK(response.payload.empty());

    cJSON* root = cJSON_Parse(response.header_json.c_str());
    REQUIRE(root != nullptr);

    cJSON* latest_seq = cJSON_GetObjectItem(root, "latest_seq");
    REQUIRE(latest_seq != nullptr);
    CHECK((latest_seq->type & 0xff) == cJSON_Number);
    CHECK(static_cast<uint64_t>(latest_seq->valuedouble) == seq);

    cJSON* frame_age_ms = cJSON_GetObjectItem(root, "frame_age_ms");
    REQUIRE(frame_age_ms != nullptr);
    CHECK((frame_age_ms->type & 0xff) == cJSON_Number);
    CHECK(frame_age_ms->valuedouble >= 1.0);

    cJSON* last_recovery_ts = cJSON_GetObjectItem(root, "last_recovery_ts");
    REQUIRE(last_recovery_ts != nullptr);
    CHECK((last_recovery_ts->type & 0xff) == cJSON_String);
    REQUIRE(last_recovery_ts->valuestring != nullptr);
    CHECK(last_recovery_ts->valuestring[0] != '\0');

    cJSON_Delete(root);
    ::close(fd);
    server.stop();
}

TEST_CASE("FrameServiceServer health escapes control characters in last_error") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::string error = std::string("line\nnext\t") + static_cast<char>(1) + "\"\\end";
    server.record_recovery(error, true);

    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.last_error == error);

    server.stop();
}

TEST_CASE("FrameServiceServer returns latest frame payload") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data = payload({1, 2, 3, 4});
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(2, 1, "uyvy", 99), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    REQUIRE(client.latest_frame(0, 0, &frame) == FrameServiceStatus::OK);
    CHECK(frame.metadata.seq == seq);
    CHECK(frame.metadata.capture_ts_ns == 99);
    CHECK(frame.metadata.width == 2);
    CHECK(frame.metadata.height == 1);
    CHECK(frame.metadata.pixel_format == "uyvy");
    CHECK(frame.data == data);

    server.stop();
}

TEST_CASE("FrameServiceServer crops raw frame when crop_black is true") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data = {
        128, 16, 128, 16,
        128, 235, 128, 235,
        128, 235, 128, 235,
        128, 16, 128, 16,
    };
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(8, 1, "uyvy", 99), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    int fd = connect_raw_client(socket_path.path);
    REQUIRE(aico::write_frame_message(
                fd,
                "{\"type\":\"request\",\"method\":\"latest_frame\",\"since_seq\":\"0\",\"timeout_ms\":0,\"format\":\"raw\",\"crop_black\":true}",
                std::vector<uint8_t>()) == FrameServiceStatus::OK);
    std::vector<uint8_t> cropped;
    const std::string header = read_response(fd, &cropped);

    CHECK(header.find("\"width\":4") != std::string::npos);
    CHECK(header.find("\"source_width\":8") != std::string::npos);
    CHECK(header.find("\"crop_x\":2") != std::string::npos);
    CHECK(header.find("\"crop_width\":4") != std::string::npos);
    CHECK(cropped == std::vector<uint8_t>{128, 235, 128, 235, 128, 235, 128, 235});

    ::close(fd);
    server.stop();
}

TEST_CASE("FrameServiceServer clamps oversized raw minimal width to source width") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data = {
        128, 16, 128, 16,
        128, 235, 128, 235,
        128, 235, 128, 235,
        128, 16, 128, 16,
    };
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(8, 1, "uyvy", 99), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    int fd = connect_raw_client(socket_path.path);
    for (const char* width : {"4294967296", "\"4294967296\"", "18446744073709549568",
                              "\"18446744073709551615\""}) {
        CAPTURE(width);
        const std::string request =
            "{\"type\":\"request\",\"method\":\"latest_frame\",\"since_seq\":\"0\",\"timeout_ms\":0,\"format\":\"raw\",\"crop_black\":true,\"minimal_width\":" +
            std::string(width) + "}";
        REQUIRE(aico::write_frame_message(fd, request, {}) == FrameServiceStatus::OK);
        std::vector<uint8_t> cropped;
        const std::string header = read_response(fd, &cropped);

        CHECK(header.find("\"width\":8") != std::string::npos);
        CHECK(header.find("\"crop_x\":0") != std::string::npos);
        CHECK(header.find("\"crop_width\":8") != std::string::npos);
        CHECK(cropped == data);
    }

    ::close(fd);
    server.stop();
}

TEST_CASE("FrameServiceServer ignores invalid numeric crop dimensions before integer conversion") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    const auto data = payload({128, 16, 128, 16, 128, 235, 128, 235,
                               128, 235, 128, 235, 128, 16, 128, 16});
    REQUIRE(server.append_frame(metadata(8, 1, "uyvy", 99), data.data(), data.size(), nullptr) == FrameServiceStatus::OK);
    const int fd = connect_raw_client(socket_path.path);
    for (const char* dimension : {"minimal_width", "screen_width", "screen_height"}) {
        for (const char* value : {"1e20", "18446744073709551616", "1e999", "-4", "4.5", "\" -1\"", "\"\\t-1\"", "\"+4\"", "\"4 \""}) {
            CAPTURE(dimension);
            CAPTURE(value);
            const std::string request =
                "{\"type\":\"request\",\"method\":\"latest_frame\",\"format\":\"raw\",\"crop_black\":true," +
                std::string(std::string(dimension) == "screen_width" ? "\"screen_height\":2," :
                            std::string(dimension) == "screen_height" ? "\"screen_width\":8," : "") + "\"" +
                std::string(dimension) + "\":" + value + "}";
            REQUIRE(aico::write_frame_message(fd, request, {}) == FrameServiceStatus::OK);
            std::vector<uint8_t> cropped;
            const std::string header = read_response(fd, &cropped);
            CHECK(header.find("\"status\":\"OK\"") != std::string::npos);
            CHECK(header.find("\"width\":4") != std::string::npos);
            CHECK(cropped == payload({128, 235, 128, 235, 128, 235, 128, 235}));
        }
    }
    ::close(fd);
    server.stop();
}

TEST_CASE("FrameServiceServer uses centered raw aspect crop for known screen width") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data = {
        128, 50, 128, 50,
        128, 80, 128, 80,
        128, 110, 128, 110,
        128, 140, 128, 140,
    };
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(8, 1, "uyvy", 99), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    int fd = connect_raw_client(socket_path.path);
    for (const char* width : {"4", "\"4\""}) {
        const std::string request =
            "{\"type\":\"request\",\"method\":\"latest_frame\",\"since_seq\":\"0\",\"timeout_ms\":0,\"format\":\"raw\",\"crop_black\":true,\"minimal_width\":" +
            std::string(width) + "}";
        REQUIRE(aico::write_frame_message(fd, request, {}) == FrameServiceStatus::OK);
        std::vector<uint8_t> cropped;
        const std::string header = read_response(fd, &cropped);

        CHECK(header.find("\"width\":4") != std::string::npos);
        CHECK(header.find("\"source_width\":8") != std::string::npos);
        CHECK(header.find("\"crop_x\":2") != std::string::npos);
        CHECK(header.find("\"crop_width\":4") != std::string::npos);
        CHECK(cropped == std::vector<uint8_t>{
            128, 80, 128, 80,
            128, 110, 128, 110,
        });
    }

    ::close(fd);
    server.stop();
}

TEST_CASE("FrameServiceServer uses centered vertical crop for wide known screen") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data;
    for (int y = 0; y < 8; ++y) {
        for (int x = 0; x < 4; ++x) {
            data.push_back(128);
            data.push_back(static_cast<uint8_t>(40 + y));
            data.push_back(128);
            data.push_back(static_cast<uint8_t>(40 + y));
        }
    }
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(8, 8, "uyvy", 99), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    int fd = connect_raw_client(socket_path.path);
    REQUIRE(aico::write_frame_message(
                fd,
                "{\"type\":\"request\",\"method\":\"latest_frame\",\"since_seq\":\"0\",\"timeout_ms\":0,\"format\":\"raw\",\"crop_black\":true,\"screen_width\":2,\"screen_height\":1}",
                std::vector<uint8_t>()) == FrameServiceStatus::OK);
    std::vector<uint8_t> cropped;
    const std::string header = read_response(fd, &cropped);

    CHECK(header.find("\"width\":8") != std::string::npos);
    CHECK(header.find("\"height\":4") != std::string::npos);
    CHECK(header.find("\"source_height\":8") != std::string::npos);
    CHECK(header.find("\"crop_x\":0") != std::string::npos);
    CHECK(header.find("\"crop_y\":2") != std::string::npos);
    CHECK(header.find("\"crop_width\":8") != std::string::npos);
    CHECK(header.find("\"crop_height\":4") != std::string::npos);
    REQUIRE(cropped.size() == 64);
    CHECK(cropped.front() == data[32]);

    ::close(fd);
    server.stop();
}

TEST_CASE("FrameServiceServer applies known-screen crop in packed YUV JPEG encoder") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data(8U * 8U * 2U, 128);
    for (size_t i = 1; i < data.size(); i += 2) {
        data[i] = 80;
    }
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(8, 8, "uyvy", 99), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    int fd = connect_raw_client(socket_path.path);
    REQUIRE(aico::write_frame_message(
                fd,
                "{\"type\":\"request\",\"method\":\"latest_frame\",\"since_seq\":\"0\",\"timeout_ms\":0,\"format\":\"jpeg\",\"quality\":80,\"crop_black\":true,\"screen_width\":2,\"screen_height\":1}",
                std::vector<uint8_t>()) == FrameServiceStatus::OK);
    std::vector<uint8_t> jpeg;
    const std::string header = read_response(fd, &jpeg);

    CHECK(header.find("\"status\":\"OK\"") != std::string::npos);
    CHECK(header.find("\"width\":8") != std::string::npos);
    CHECK(header.find("\"height\":4") != std::string::npos);
    CHECK(header.find("\"source_width\":8") != std::string::npos);
    CHECK(header.find("\"source_height\":8") != std::string::npos);
    CHECK(header.find("\"crop_x\":0") != std::string::npos);
    CHECK(header.find("\"crop_y\":2") != std::string::npos);
    CHECK(header.find("\"crop_width\":8") != std::string::npos);
    CHECK(header.find("\"crop_height\":4") != std::string::npos);
    CHECK(jpeg == std::vector<uint8_t>{0xff, 0xd8, 0xff, 0xd9});

    ::close(fd);
    server.stop();
}

TEST_CASE("FrameServiceServer returns NO_NEW_FRAME for nonblocking latest request") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data = payload({7});
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(1, 1, "uyvy", 1), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    CHECK(client.latest_frame(seq, 0, &frame) == FrameServiceStatus::NO_NEW_FRAME);

    server.stop();
}

TEST_CASE("FrameServiceServer long-polls until a newer frame arrives") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    FrameServiceStatus status = FrameServiceStatus::INTERNAL_ERROR;

    std::thread waiter([&]() {
        status = client.latest_frame(0, 1000, &frame);
    });

    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    std::vector<uint8_t> data = payload({9, 8});
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(1, 1, "uyvy", 123), data.data(), data.size(), &seq) == FrameServiceStatus::OK);
    waiter.join();

    REQUIRE(status == FrameServiceStatus::OK);
    CHECK(frame.metadata.seq == seq);
    CHECK(frame.data == data);

    server.stop();
}

TEST_CASE("FrameServiceServer stop releases active long-poll clients before destruction") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    FrameServiceStatus status = FrameServiceStatus::INTERNAL_ERROR;

    std::thread waiter([&]() {
        status = client.latest_frame(0, 5000, &frame);
    });

    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    server.stop();
    waiter.join();
    bool released = status == FrameServiceStatus::TIMEOUT || status == FrameServiceStatus::TRANSPORT_ERROR;
    CHECK(released);
}

TEST_CASE("FrameServiceServer marks cached frames stale while recovering") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data = payload({1, 2});
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(1, 1, "uyvy", 10), data.data(), data.size(), &seq) == FrameServiceStatus::OK);
    server.set_state("RECOVERING");

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    REQUIRE(client.latest_frame(0, 0, &frame) == FrameServiceStatus::OK);
    CHECK(frame.metadata.stale);
    server.stop();
}

TEST_CASE("FrameServiceServer returns SERVICE_RECOVERING without cached frame") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    server.set_state("RECOVERING");

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    CHECK(client.latest_frame(0, 0, &frame) == FrameServiceStatus::SERVICE_RECOVERING);
    server.stop();
}

TEST_CASE("FrameServiceServer wakes long-poll clients when entering recovery") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data = payload({1, 2});
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(1, 1, "uyvy", 10), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    FrameServiceStatus status = FrameServiceStatus::INTERNAL_ERROR;
    std::thread waiter([&]() {
        status = client.latest_frame(seq, 5000, &frame);
    });

    std::this_thread::sleep_for(std::chrono::milliseconds(50));
    server.set_state("RECOVERING");
    waiter.join();

    REQUIRE(status == FrameServiceStatus::OK);
    CHECK(frame.metadata.seq == seq);
    CHECK(frame.metadata.stale);
    server.stop();
}

TEST_CASE("FrameServiceServer restart request invokes registered handler") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    bool restarted = false;
    server.set_restart_handler([&]() { restarted = true; });
    REQUIRE(server.start() == FrameServiceStatus::OK);

    FrameServiceClient client(socket_path.path.c_str());
    CHECK(client.restart() == FrameServiceStatus::OK);
    CHECK(restarted);
    server.stop();
}

TEST_CASE("FrameServiceServer supports get_frame and list_frames") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 2);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> one = payload({128, 16, 128, 16, 128, 235, 128, 235,
                                       128, 235, 128, 235, 128, 16, 128, 16});
    std::vector<uint8_t> two(16, 128);
    uint64_t seq1 = 0;
    uint64_t seq2 = 0;
    REQUIRE(server.append_frame(metadata(8, 1, "uyvy", 10), one.data(), one.size(), &seq1) == FrameServiceStatus::OK);
    REQUIRE(server.append_frame(metadata(8, 1, "uyvy", 20), two.data(), two.size(), &seq2) == FrameServiceStatus::OK);

    FrameServiceClient client(socket_path.path.c_str());
    FrameResult frame;
    REQUIRE(client.get_frame(seq1, &frame) == FrameServiceStatus::OK);
    CHECK(frame.data == one);

    const int fd = connect_raw_client(socket_path.path);
    for (const char* options : {"\"format\":\"jpeg\"", "\"crop_black\":true",
                                "\"crop_black\":true,\"minimal_width\":4",
                                "\"crop_black\":true,\"screen_width\":2,\"screen_height\":1"}) {
        CAPTURE(options);
        const std::string request = "{\"type\":\"request\",\"method\":\"get_frame\",\"seq\":\"" +
                                    std::to_string(seq1) + "\"," + options + "}";
        REQUIRE(aico::write_frame_message(fd, request, {}) == FrameServiceStatus::OK);
        std::vector<uint8_t> raw;
        const std::string header = read_response(fd, &raw);
        CHECK(header.find("\"status\":\"OK\"") != std::string::npos);
        CHECK(header.find("\"width\":8") != std::string::npos);
        CHECK(header.find("\"pixel_format\":\"uyvy\"") != std::string::npos);
        CHECK(raw == one);
    }
    ::close(fd);

    aico::FrameListResult list;
    REQUIRE(client.list_frames(2, &list) == FrameServiceStatus::OK);
    REQUIRE(list.frames.size() == 2);
    CHECK(list.frames[0].seq == seq1);
    CHECK(list.frames[1].seq == seq2);

    server.stop();
}

TEST_CASE("FrameServiceServer get_frame ignores frame transformation options") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 2);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    const std::vector<uint8_t> original = {
        128, 16, 128, 16,
        128, 235, 128, 235,
        128, 235, 128, 235,
        128, 16, 128, 16,
    };
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(8, 1, "uyvy", 10), original.data(), original.size(), &seq) == FrameServiceStatus::OK);

    const int fd = connect_raw_client(socket_path.path);
    REQUIRE(aico::write_frame_message(fd,
        "{\"type\":\"request\",\"method\":\"get_frame\",\"seq\":\"1\",\"format\":\"jpeg\",\"crop_black\":true,\"minimal_width\":4,\"screen_width\":2,\"screen_height\":1}",
        {}) == FrameServiceStatus::OK);
    std::vector<uint8_t> response;
    const std::string header = read_response(fd, &response);
    ::close(fd);

    CHECK(header.find("\"width\":8") != std::string::npos);
    CHECK(header.find("\"pixel_format\":\"uyvy\"") != std::string::npos);
    CHECK(header.find("\"crop_width\"") == std::string::npos);
    CHECK(response == original);
    server.stop();
}

TEST_CASE("FrameServiceServer rejects out-of-range numeric crop widths before conversion") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 2);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    const std::vector<uint8_t> original = {
        128, 16, 128, 16,
        128, 235, 128, 235,
        128, 235, 128, 235,
        128, 16, 128, 16,
    };
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(8, 1, "uyvy", 10), original.data(), original.size(), &seq) == FrameServiceStatus::OK);

    for (const std::string& oversized : {"1e20", "\"18446744073709551616\""}) {
        const int fd = connect_raw_client(socket_path.path);
        const std::string request =
            "{\"type\":\"request\",\"method\":\"latest_frame\",\"since_seq\":\"0\",\"timeout_ms\":0,\"format\":\"raw\",\"crop_black\":true,\"minimal_width\":" + oversized + "}";
        REQUIRE(aico::write_frame_message(fd, request, {}) == FrameServiceStatus::OK);
        std::vector<uint8_t> cropped;
        const std::string header = read_response(fd, &cropped);
        ::close(fd);
        CHECK(header.find("\"width\":4") != std::string::npos);
        CHECK(cropped == std::vector<uint8_t>{128, 235, 128, 235, 128, 235, 128, 235});
    }
    server.stop();
}

TEST_CASE("FrameServiceServer limits concurrent large payload sends without blocking health") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    REQUIRE(server.start() == FrameServiceStatus::OK);
    std::vector<uint8_t> data(16 * 1024 * 1024, 7);
    uint64_t seq = 0;
    REQUIRE(server.append_frame(metadata(1, 1, "uyvy", 123), data.data(), data.size(), &seq) == FrameServiceStatus::OK);

    int slow_fd = connect_raw_client(socket_path.path);
    request_latest_frame_raw(slow_fd);
    aico::FrameWirePrefix prefix{};
    read_response_header(slow_fd, &prefix);
    REQUIRE(prefix.payload_len == data.size());

    int waiting_fd = connect_raw_client(socket_path.path);
    request_latest_frame_raw(waiting_fd);
    CHECK_FALSE(fd_readable_within(waiting_fd, 100));

    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;
    CHECK(client.health(&health) == FrameServiceStatus::OK);

    ::close(slow_fd);
    read_response_header(waiting_fd, &prefix);
    CHECK(prefix.payload_len == data.size());
    ::close(waiting_fd);

    server.stop();
}

namespace {
class RetainedImage : public aico::FrameImage {
public:
    std::vector<uint8_t> raw;
    std::vector<uint8_t> jpeg;
    mutable std::atomic<int> raw_copies{0};
    mutable std::atomic<int> encodes{0};
    mutable std::atomic<int> quality{0};
    bool encoder_available = true;
    bool crop_available = false;
    uint32_t luma_stride = 0;
    uint32_t nv12_height = 0;
    bool resize_available = false;
    mutable std::atomic<uint32_t> crop_x{0}, crop_y{0}, crop_width{0}, crop_height{0};
    bool copy_raw(std::vector<uint8_t>* output) const override {
        ++raw_copies;
        *output = raw;
        return true;
    }
    bool luma_view(aico::FrameLumaView* view) const override {
        if (!luma_stride) return false;
        *view = {raw.data(), raw.size(), luma_stride, 1};
        return true;
    }
    bool nv12_view(aico::FrameNV12View* view) const override {
        if (!nv12_height || raw.size() != luma_stride*nv12_height*3/2) return false;
        *view = {raw.data(), raw.data()+luma_stride*nv12_height, luma_stride, nv12_height, luma_stride};
        return true;
    }
    bool resize_rgb(const FrameMetadata& crop, uint32_t w, uint32_t h,
                    std::vector<uint8_t>* output, aico::FrameTiming*) const override {
        if (!resize_available || crop.width != 100 || crop.height != 200) return false;
        output->assign(w*h*3, 235);
        return true;
    }
    bool encode_jpeg(int requested_quality, std::vector<uint8_t>* output,
                     aico::FrameTiming*) const override {
        ++encodes;
        quality = requested_quality;
        if (!encoder_available) return false;
        if (jpeg.empty()) *output = {0xff, 0xd8, 0xff, 0xd9};
        else *output = jpeg;
        return true;
    }
    bool encode_jpeg_crop(int, uint32_t x, uint32_t y, uint32_t width, uint32_t height,
                          std::vector<uint8_t>* output, aico::FrameTiming*) const override {
        if (!crop_available) return false;
        crop_x = x;
        crop_y = y;
        crop_width = width;
        crop_height = height;
        *output = {0xff, 0xd8, 0xff, 0xd9};
        return true;
    }
};
}

TEST_CASE("encoded video samples active bounds at 5 Hz, including failed detections") {
    struct Image : RetainedImage {
        mutable int samples = 0;
        bool active_area(aico::FrameActiveArea* area) const override {
            if (++samples == 2) return false;
            area->x = 10;
            area->width = 100;
            area->height = 200;
            return true;
        }
    } image;
    aico::VideoActiveAreaSampler sampler;
    const auto start = aico::VideoActiveAreaSampler::Clock::time_point{};
    auto frame = metadata(320, 200, "nv12", 0);
    const auto sample = [&](int ms) {
        sampler.apply(image, frame, start + std::chrono::milliseconds(ms));
    };

    sample(0);
    CHECK(image.samples == 1);
    CHECK_FALSE(frame.active_cached);
    frame = metadata(320, 200, "nv12", 0);
    sample(199);
    CHECK(image.samples == 1);
    CHECK(frame.active_cached);
    CHECK(frame.active_x == 10);
    CHECK(frame.active_width == 100);
    sample(200);
    CHECK(image.samples == 2);
    CHECK_FALSE(frame.active_cached);
    CHECK(frame.active_width == 0);
    CHECK(frame.active_height == 0);
    sample(399);
    CHECK(image.samples == 2);
    CHECK_FALSE(frame.active_cached);
    CHECK(frame.active_width == 0);
    sample(400);
    CHECK(image.samples == 3);
    CHECK_FALSE(frame.active_cached);
    CHECK(frame.active_width == 100);

    frame.height = 240;
    sample(401);
    CHECK(image.samples == 4);
    frame.width = 400;
    sample(402);
    CHECK(image.samples == 5);
}

TEST_CASE("latest_frame opt-in returns matching ordinary and annotated JPEGs in one response") {
    TempSocketPath path;
    auto image = std::make_shared<RetainedImage>();
    std::vector<uint8_t> white(64 * 64 * 3, 255);
    REQUIRE(aico::encode_frame_to_jpeg_hw(white.data(), 64, 64, 80, &image->jpeg,
                                          nullptr, nullptr, nullptr, nullptr, 0, false));
    std::atomic<int> detections(0);
    std::atomic<bool> active(false);
    bool fail = false, empty = false;
    SUBCASE("detected control") {}
    SUBCASE("no controls") { empty = true; }
    SUBCASE("unavailable detector") { fail = true; }
    FrameServiceServer server(path.path.c_str(), 1,
        [&](const aico::DetectorImage& input, GroundingDetections* result) {
            ++detections;
            if (input.jpeg != image->jpeg || !input.resized_rgb.empty() ||
                input.width != 64 || input.height != 64 || fail) return false;
            result->count = empty ? 0 : 1;
            result->boxes[0] = {8, 20, 40, 42};
            return true;
        });
    server.set_stream_handler([&](bool enabled) { active = enabled; });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    ScopedClient stream(connect_raw_client(path.path));
    REQUIRE(aico::write_uds_message(stream, R"({"method":"capture_session"})", {}) == FrameServiceStatus::OK);
    std::vector<uint8_t> ack;
    REQUIRE(read_response(stream, &ack).find("\"status\":\"OK\"") != std::string::npos);
    REQUIRE(active);
    server.publish_stream_frame(metadata(64,64,"nv12",100), {}, image);
    for (const char* header : {R"({"method":"latest_frame","format":"jpeg"})",
                               R"({"method":"latest_frame","format":"jpeg","grounding":false})"}) {
        aico::UdsMessage plain;
        REQUIRE(aico::uds_request_once(path.path, header, {}, &plain) == FrameServiceStatus::OK);
        CHECK(plain.header_json.find("grounding") == std::string::npos);
        CHECK(plain.payload == image->jpeg);
        CHECK(detections == 0);
    }
    aico::UdsMessage response;
    REQUIRE(aico::uds_request_once(path.path,
        R"({"method":"latest_frame","format":"jpeg","quality":80,"grounding":true})",
        {}, &response) == FrameServiceStatus::OK);
    CHECK(image->raw_copies == 0);
    CHECK(image->encodes == 3);
    CHECK(detections == 1);
    const size_t n = image->jpeg.size();
    REQUIRE(response.payload.size() >= n);
    CHECK(std::equal(image->jpeg.begin(), image->jpeg.end(), response.payload.begin()));
    CHECK(response.header_json.find("\"status\":\"OK\"") != std::string::npos);
    CHECK(response.header_json.find("\"grounding\":{\"bytes\":" +
          std::to_string(response.payload.size() - n) + ",") != std::string::npos);
    if (fail) {
        CHECK(response.payload.size() == n);
        CHECK(response.header_json.find("detector unavailable") != std::string::npos);
    } else if (empty) {
        REQUIRE(response.payload.size() == 2*n);
        CHECK(std::equal(image->jpeg.begin(), image->jpeg.end(), response.payload.begin()+n));
        CHECK(response.header_json.find("\"elements\":[]") != std::string::npos);
    } else {
        CHECK(response.header_json.find(R"("id":1,"center":[24,31],"box":[8,20,40,42])") != std::string::npos);
        std::unique_ptr<uint8_t, decltype(&free)> marked(
            decode_grounding_jpeg(response.payload.data()+n, response.payload.size()-n,64,64),free);
        REQUIRE(marked != nullptr);
        CHECK(marked.get()[3*(20*64+8)] < 180);
    }
    stream.close();
    server.stop();
}

TEST_CASE("grounded progress response appends unmarked samples and never paints the DMA frame") {
    TempSocketPath path;
    auto image = std::make_shared<RetainedImage>();
    image->luma_stride = 100;
    image->nv12_height = 200;
    SUBCASE("hardware resize") { image->resize_available = true; }
    SUBCASE("unavailable RGA uses JPEG") {}
    image->raw.assign(100*200*3/2, 128);
    std::fill(image->raw.begin(), image->raw.begin()+100*200, 235);
    const auto original = image->raw;
    std::vector<uint8_t> white(100*200*3, 255);
    REQUIRE(aico::encode_frame_to_jpeg_hw(white.data(), 100, 200, 90, &image->jpeg,
                                          nullptr, nullptr, nullptr, nullptr, 0, false));
    FrameServiceServer server(path.path.c_str(), 1,
        [&](const aico::DetectorImage& input, GroundingDetections* result) {
            if (input.width != 100 || input.height != 200 || input.jpeg != image->jpeg ||
                input.resized_rgb.size() != (image->resize_available ? 480*960*3 : 0)) return false;
            result->count = 1;
            result->boxes[0] = {0, 16, 40, 42};
            return true;
        });
    server.set_stream_handler([](bool) {});
    REQUIRE(server.start() == FrameServiceStatus::OK);
    ScopedClient stream(connect_raw_client(path.path));
    REQUIRE(aico::write_uds_message(stream, R"({"method":"capture_session"})", {}) == FrameServiceStatus::OK);
    std::vector<uint8_t> ack;
    REQUIRE(read_response(stream, &ack).find("\"status\":\"OK\"") != std::string::npos);
    server.publish_stream_frame(metadata(100,200,"nv12",100), {}, image);
    aico::UdsMessage response;
    REQUIRE(aico::uds_request_once(path.path,
        R"({"method":"latest_frame","format":"jpeg","quality":90,"grounding":true,"progress_v1":{}})",
        {}, &response) == FrameServiceStatus::OK);
    CHECK(image->raw == original);
    CHECK(image->raw_copies == 0);
    REQUIRE(response.header_json.find("\"progress_v1_bytes\":38400") != std::string::npos);
    const size_t n = image->jpeg.size();
    REQUIRE(response.payload.size() > n+38400);
    const size_t end = response.payload.size()-38400;
    CHECK(response.payload[end] == 235);
    CHECK(response.payload[end+4] == 128);
    std::unique_ptr<uint8_t, decltype(&free)> marked(
        decode_grounding_jpeg(response.payload.data()+n, end-n, 100, 200), free);
    REQUIRE(marked != nullptr);
    CHECK(marked.get()[3*(16*100+8)] < 180);
    stream.close();
    server.stop();
}

TEST_CASE("stability requests sample a padded DMA image without copying raw pixels or disturbing video") {
    TempSocketPath socket_path;
    std::atomic<bool> active(false);
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([&](bool enabled) { active = enabled; });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    ScopedClient stream(connect_raw_client(socket_path.path));
    REQUIRE(aico::write_uds_message(stream, R"({"method":"video_stream","format":"jpeg"})", {}) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && !active; ++i) std::this_thread::sleep_for(std::chrono::milliseconds(5));
    REQUIRE(active);
    auto image = std::make_shared<RetainedImage>();
    image->luma_stride = 12;
    image->raw.assign(12 * 6, 255);
    for (int y = 0; y < 6; ++y)
        for (int x = 0; x < 10; ++x) image->raw[y * 12 + x] = 10 * y + x;
    auto meta = metadata(10, 6, "nv12", 100);
    meta.bytes = 90;
    meta.stride = 10;
    server.publish_stream_frame(meta, {}, image);
    std::vector<uint8_t> jpeg;
    REQUIRE(read_response(stream, &jpeg).find("\"status\":\"OK\"") != std::string::npos);
    aico::UdsMessage grid;
    REQUIRE(aico::uds_request_once(socket_path.path,
        R"({"method":"latest_frame","format":"raw","luma_grid":{"source_width":10,"source_height":6,"x":1,"y":1,"width":7,"height":5,"ignore_top_percent":20,"columns":2,"rows":2,"step":2}})",
        {}, &grid) == FrameServiceStatus::OK);
    CHECK(grid.header_json.find("\"pixel_format\":\"luma_grid\"") != std::string::npos);
    // Each column restarts its step at its own left edge (1,3 and 4,6).
    CHECK(grid.payload == payload({44,0,0,0,2,0,0,0, 50,0,0,0,2,0,0,0,
                                   84,0,0,0,2,0,0,0, 90,0,0,0,2,0,0,0}));
    CHECK(image->raw_copies == 0);
    meta.capture_ts_ns++;
    server.publish_stream_frame(meta, {}, image);
    REQUIRE(read_response(stream, &jpeg).find("\"status\":\"OK\"") != std::string::npos);
    CHECK(image->encodes == 2);
    stream.close();
    server.stop();
}

TEST_CASE("automatic JPEG crops read only the current DMA luma, including after rotation") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([](bool) {});
    REQUIRE(server.start() == FrameServiceStatus::OK);
    ScopedClient lease(connect_raw_client(socket_path.path));
    REQUIRE(aico::write_uds_message(lease, R"({"method":"capture_session"})", {}) == FrameServiceStatus::OK);
    aico::UdsMessage reply;
    REQUIRE(aico::read_uds_message(lease, &reply) == FrameServiceStatus::OK);
    for (int orientation = 0; orientation < 2; ++orientation) {
        auto image = std::make_shared<RetainedImage>();
        image->luma_stride = 16;
        image->crop_available = true;
        image->raw.assign(16 * 8, 255);  // Bright padding must not influence the crop.
        for (int y = 0; y < 8; ++y) {
            for (int x = 0; x < 12; ++x) {
                const bool content = orientation ? y < 6 : x >= 4 && x < 8;
                image->raw[16 * y + x] = content ? 180 : 16;
            }
        }
        auto meta = metadata(12, 8, "nv12", 100 + orientation);
        meta.bytes = 12 * 8 * 3 / 2;
        meta.stride = 12;
        server.publish_stream_frame(meta, {}, image);
        REQUIRE(aico::uds_request_once(socket_path.path,
            R"({"method":"latest_frame","format":"jpeg","crop_black":true,"screen_width":2,"screen_height":4})",
            {}, &reply) == FrameServiceStatus::OK);
        CHECK(reply.payload == payload({0xff, 0xd8, 0xff, 0xd9}));
        CHECK(image->crop_x == (orientation ? 0 : 4));
        CHECK(image->crop_width == (orientation ? 12 : 4));
        CHECK(image->crop_height == (orientation ? 6 : 8));
        REQUIRE(aico::uds_request_once(socket_path.path,
            R"({"method":"latest_frame","format":"jpeg","crop_black":true})",
            {}, &reply) == FrameServiceStatus::OK);
        CHECK(image->crop_width == (orientation ? 12 : 4));
        CHECK(image->raw_copies == 0);
    }
}

TEST_CASE("omitted video JPEG quality uses 80 while screenshots keep 20") {
    TempSocketPath socket_path;
    std::atomic<bool> active(false);
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([&](bool enabled) { active = enabled; });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    ScopedClient stream(connect_raw_client(socket_path.path));
    REQUIRE(aico::write_uds_message(stream, R"({"method":"video_stream","format":"jpeg"})", {}) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && !active; ++i) std::this_thread::sleep_for(std::chrono::milliseconds(5));
    REQUIRE(active);
    auto image = std::make_shared<RetainedImage>();
    image->raw.assign(12, 128);
    auto meta = metadata(4, 2, "nv12", 100);
    meta.bytes = 12;
    meta.stride = 4;
    server.publish_stream_frame(meta, {}, image);
    std::vector<uint8_t> jpeg;
    REQUIRE(read_response(stream, &jpeg).find("\"status\":\"OK\"") != std::string::npos);
    CHECK(image->quality == 80);
    aico::UdsMessage screenshot;
    REQUIRE(aico::uds_request_once(socket_path.path, R"({"method":"latest_frame","format":"jpeg"})", {}, &screenshot) == FrameServiceStatus::OK);
    CHECK(image->quality == 20);
    stream.close();
    server.stop();
}

TEST_CASE("video frames are also available through screenshot and frame lookup APIs") {
    bool jpeg = false, retained = false, fallback = false;
    SUBCASE("raw video") {}
    SUBCASE("JPEG video") { jpeg = true; }
    SUBCASE("DMA raw video") { retained = true; }
    SUBCASE("DMA JPEG video avoids raw copies") { retained = jpeg = true; }
    SUBCASE("DMA JPEG failure materializes raw for fallback") { retained = jpeg = fallback = true; }
    TempSocketPath socket_path;
    std::atomic<int> captures(0);
    FrameServiceServer server(socket_path.path.c_str(), 4);
    server.set_capture_handler([&](uint32_t, FrameMetadata*, std::vector<uint8_t>*) {
        ++captures;
        return FrameServiceStatus::INTERNAL_ERROR;
    });
    server.set_stream_handler([](bool) {});
    server.set_state("RUNNING");
    REQUIRE(server.start() == FrameServiceStatus::OK);
    FrameServiceClient client(socket_path.path.c_str());
    aico::FrameVideoStream stream;
    aico::VideoStreamOptions options;
    options.format = jpeg ? "jpeg" : "raw";
    REQUIRE(stream.open(socket_path.path.c_str(), options) == FrameServiceStatus::OK);
    HealthResult health;
    for (int i = 0; i < 100; ++i) {
        REQUIRE(client.health(&health) == FrameServiceStatus::OK);
        if (health.active_video_streams == 1) break;
        std::this_thread::sleep_for(std::chrono::milliseconds(5));
    }
    REQUIRE(health.active_video_streams == 1);
    const auto raw = payload({128, 64, 128, 64, 128, 64, 128, 64});
    std::shared_ptr<RetainedImage> image(new RetainedImage());
    image->raw = raw;
    image->encoder_available = !fallback;
    FrameMetadata first = metadata(2, 2, "uyvy", 100);
    first.bytes = raw.size();
    server.publish_stream_frame(first, retained ? std::vector<uint8_t>() : std::vector<uint8_t>(raw),
                                  retained ? image : nullptr);
    FrameResult video;
    REQUIRE(stream.read_frame(&video) == FrameServiceStatus::OK);
    CHECK(video.metadata.pixel_format == (jpeg ? "jpeg" : "uyvy"));
    CHECK(video.data == (jpeg ? payload({0xff, 0xd8, 0xff, 0xd9}) : raw));
    if (retained) {
        CHECK(image->raw_copies.load() == ((!jpeg || fallback) ? 1 : 0));
        CHECK(image->encodes.load() == (jpeg ? 1 : 0));
    }
    FrameResult screenshot;
    REQUIRE(client.latest_frame(0, 200, &screenshot) == FrameServiceStatus::OK);
    CHECK(screenshot.metadata.seq == video.metadata.seq);
    CHECK(screenshot.data == raw);
    REQUIRE(client.get_frame(video.metadata.seq, &screenshot) == FrameServiceStatus::OK);
    CHECK(screenshot.data == raw);
    if (retained) CHECK(image->raw_copies.load() == ((!jpeg || fallback) ? 3 : 2));
    FrameListResult list;
    REQUIRE(client.list_frames(8, &list) == FrameServiceStatus::OK);
    REQUIRE(list.frames.size() == 1);
    CHECK(list.frames[0].seq == video.metadata.seq);
    CHECK(client.latest_frame(video.metadata.seq, 20, &screenshot) == FrameServiceStatus::TIMEOUT);
    CHECK(captures.load() == 0);
    server.publish_stream_frame(metadata(2, 2, "uyvy", 200), std::vector<uint8_t>(raw));
    REQUIRE(stream.read_frame(&video) == FrameServiceStatus::OK);
    CHECK(video.metadata.capture_ts_ns == 200);
    CHECK(client.get_frame(list.frames[0].seq, &screenshot) == FrameServiceStatus::FRAME_NOT_FOUND);
    stream.close();
    server.stop();
}

TEST_CASE("DMA JPEG crop preserves source coordinates and the uncropped stream frame") {
    TempSocketPath socket_path;
    FrameServiceServer server(socket_path.path.c_str(), 4);
    server.set_capture_handler([](uint32_t, FrameMetadata*, std::vector<uint8_t>*) {
        return FrameServiceStatus::INTERNAL_ERROR;
    });
    server.set_stream_handler([](bool) {});
    server.set_state("RUNNING");
    REQUIRE(server.start() == FrameServiceStatus::OK);
    aico::FrameVideoStream stream;
    aico::VideoStreamOptions options;
    options.format = "raw";
    REQUIRE(stream.open(socket_path.path.c_str(), options) == FrameServiceStatus::OK);
    FrameServiceClient client(socket_path.path.c_str());
    HealthResult health;
    for (int i = 0; i < 100; ++i) {
        REQUIRE(client.health(&health) == FrameServiceStatus::OK);
        if (health.active_video_streams) break;
        std::this_thread::sleep_for(std::chrono::milliseconds(5));
    }
    REQUIRE(health.active_video_streams == 1);
    std::shared_ptr<RetainedImage> image(new RetainedImage());
    image->raw.assign(8 * 4 * 3 / 2, 128);
    image->crop_available = true;
    FrameMetadata meta = metadata(8, 4, "nv12", 100);
    meta.stride = 8;
    meta.bytes = image->raw.size();
    server.publish_stream_frame(meta, {}, image);
    FrameResult video;
    REQUIRE(stream.read_frame(&video) == FrameServiceStatus::OK);
    const int fd = connect_raw_client(socket_path.path);
    REQUIRE(aico::write_frame_message(fd,
        "{\"type\":\"request\",\"method\":\"latest_frame\",\"format\":\"jpeg\",\"crop_black\":true,\"minimal_width\":4}",
        {}) == FrameServiceStatus::OK);
    std::vector<uint8_t> jpeg;
    const std::string header = read_response(fd, &jpeg);
    ::close(fd);
    CHECK(header.find("\"width\":4") != std::string::npos);
    CHECK(header.find("\"source_width\":8") != std::string::npos);
    CHECK(header.find("\"crop_x\":2") != std::string::npos);
    CHECK(image->crop_x == 2);
    CHECK(image->crop_y == 0);
    CHECK(image->crop_width == 4);
    CHECK(image->crop_height == 4);
    CHECK(image->raw_copies == 1);  // Only the raw video response reads pixels.
    CHECK(jpeg == payload({0xff, 0xd8, 0xff, 0xd9}));
    FrameResult original;
    REQUIRE(client.get_frame(video.metadata.seq, &original) == FrameServiceStatus::OK);
    CHECK(original.metadata.width == 8);
    CHECK(original.data == image->raw);
    const int lookup_fd = connect_raw_client(socket_path.path);
    const std::string lookup_request =
        "{\"type\":\"request\",\"method\":\"get_frame\",\"seq\":\"" + std::to_string(video.metadata.seq) +
        "\",\"format\":\"jpeg\",\"crop_black\":true,\"minimal_width\":4}";
    REQUIRE(aico::write_frame_message(lookup_fd, lookup_request, {}) == FrameServiceStatus::OK);
    std::vector<uint8_t> raw;
    const std::string lookup_header = read_response(lookup_fd, &raw);
    ::close(lookup_fd);
    CHECK(lookup_header.find("\"width\":8") != std::string::npos);
    CHECK(lookup_header.find("\"pixel_format\":\"nv12\"") != std::string::npos);
    CHECK(raw == image->raw);
    stream.close();
    server.stop();
}

TEST_CASE("video timeout and service stop release subscriptions without a first frame") {
    bool stop = false;
    SUBCASE("no frame before timeout") {}
    SUBCASE("service stops while waiting") { stop = true; }
    TempSocketPath socket_path;
    std::atomic<bool> active(false);
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([&](bool enabled) { active = enabled; });
    server.set_state("RUNNING");
    REQUIRE(server.start() == FrameServiceStatus::OK);
    aico::FrameVideoStream stream;
    aico::VideoStreamOptions options;
    options.timeout_ms = stop ? 4000 : 100;
    REQUIRE(stream.open(socket_path.path.c_str(), options) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && !active; ++i) {
        std::this_thread::sleep_for(std::chrono::milliseconds(1));
    }
    REQUIRE(active.load());
    if (stop) server.stop();
    FrameResult frame;
    CHECK(stream.read_frame(&frame) == (stop ? FrameServiceStatus::SERVICE_RECOVERING : FrameServiceStatus::TIMEOUT));
    CHECK_FALSE(active.load());
    CHECK(stream.read_frame(&frame) == FrameServiceStatus::TRANSPORT_ERROR);
    server.stop();
}

TEST_CASE("video subscription groups retain the handler that started capture") {
    bool clear = false;
    SUBCASE("replace the configured handler") {}
    SUBCASE("clear the configured handler") { clear = true; }
    TempSocketPath socket_path;
    std::atomic<int> first_starts(0), first_stops(0), next_starts(0), next_stops(0);
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([&](bool enabled) { enabled ? ++first_starts : ++first_stops; });
    server.set_state("RUNNING");
    REQUIRE(server.start() == FrameServiceStatus::OK);
    aico::FrameVideoStream stream;
    aico::VideoStreamOptions options;
    options.timeout_ms = 200;
    REQUIRE(stream.open(socket_path.path.c_str(), options) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && first_starts == 0; ++i) {
        std::this_thread::sleep_for(std::chrono::milliseconds(1));
    }
    REQUIRE(first_starts == 1);
    std::function<void(bool)> replacement;
    if (!clear) replacement = [&](bool enabled) { enabled ? ++next_starts : ++next_stops; };
    server.set_stream_handler(replacement);
    FrameResult frame;
    REQUIRE(stream.read_frame(&frame) == FrameServiceStatus::TIMEOUT);
    CHECK(first_stops == 1);
    CHECK(next_starts == 0);
    CHECK(next_stops == 0);
    REQUIRE(stream.open(socket_path.path.c_str(), options) == FrameServiceStatus::OK);
    CHECK(stream.read_frame(&frame) == (clear ? FrameServiceStatus::SERVICE_RECOVERING
                                             : FrameServiceStatus::TIMEOUT));
    CHECK(first_starts == 1);
    CHECK(first_stops == 1);
    CHECK(next_starts == (clear ? 0 : 1));
    CHECK(next_stops == (clear ? 0 : 1));
    server.stop();
}

TEST_CASE("a stalled video reader cannot block screenshot payloads") {
    TempSocketPath socket_path;
    std::atomic<bool> active(false);
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([&](bool enabled) { active = enabled; });
    server.set_capture_handler([](uint32_t, FrameMetadata*, std::vector<uint8_t>*) {
        return FrameServiceStatus::INTERNAL_ERROR;
    });
    server.set_state("RUNNING");
    REQUIRE(server.start() == FrameServiceStatus::OK);
    ScopedClient stalled(connect_raw_client(socket_path.path));
    int buffer_size = 1024;
    setsockopt(stalled, SOL_SOCKET, SO_RCVBUF, &buffer_size, sizeof(buffer_size));
    REQUIRE(aico::write_frame_message(stalled,
        R"({"method":"video_stream","format":"raw","fps":60})", {}) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && !active; ++i) {
        std::this_thread::sleep_for(std::chrono::milliseconds(2));
    }
    REQUIRE(active.load());
    server.publish_stream_frame(metadata(1024, 512, "uyvy", 100), std::vector<uint8_t>(1024 * 512 * 2, 128));
    REQUIRE(fd_readable_within(stalled, 200));
    FrameServiceClient client(socket_path.path.c_str());
    FrameResult screenshot;
    const auto started = std::chrono::steady_clock::now();
    REQUIRE(client.latest_frame(0, 200, &screenshot) == FrameServiceStatus::OK);
    CHECK(screenshot.data.size() == 1024 * 512 * 2);
    CHECK(std::chrono::steady_clock::now() - started < std::chrono::milliseconds(800));
    stalled.close();
    server.stop();
    CHECK_FALSE(active.load());
}

TEST_CASE("video pacing includes time spent sending a frame") {
    bool recover = false;
    SUBCASE("normal pacing") {}
    SUBCASE("a completed recovery still ends a blocked subscription") { recover = true; }
    TempSocketPath socket_path;
    std::atomic<bool> active(false);
    FrameServiceServer server(socket_path.path.c_str(), 4);
    server.set_stream_handler([&](bool enabled) { active = enabled; });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    server.set_state("RUNNING");

    ScopedClient fd(connect_raw_client(socket_path.path));
    REQUIRE(aico::write_uds_message(fd,
        R"({"method":"video_stream","format":"raw","fps":4})", {}) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && !active; ++i) {
        std::this_thread::sleep_for(std::chrono::milliseconds(5));
    }
    REQUIRE(active);
    const size_t size = 4 * 1024 * 1024;
    server.publish_stream_frame(metadata(2048, 1024, "uyvy", 100),
                                std::vector<uint8_t>(size, 128));
    aico::FrameWirePrefix prefix{};
    read_response_header(fd, &prefix);
    REQUIRE(prefix.payload_len == size);
    if (recover) {
        server.record_recovery("injected recovery during send", true);
        server.set_state("RUNNING");
    }
    server.publish_stream_frame(metadata(2048, 1024, "uyvy", 200),
                                std::vector<uint8_t>(size, 128));
    // Keep the first send blocked for most of the 250 ms frame period.
    std::this_thread::sleep_for(std::chrono::milliseconds(200));
    std::vector<uint8_t> received(size);
    read_exact_or_fail(fd, received.data(), received.size());
    CHECK(fd_readable_within(fd, 180));
    if (recover) {
        std::vector<uint8_t> error_payload;
        CHECK(read_response(fd, &error_payload).find("SERVICE_RECOVERING") != std::string::npos);
        CHECK(error_payload.empty());
    }
    fd.close();
    server.stop();
}

TEST_CASE("a new video subscription group rejects a previous group's captured frame") {
    TempSocketPath socket_path;
    std::atomic<bool> active(false);
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([&](bool enabled) { active = enabled; });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    aico::FrameVideoStream stream;
    aico::VideoStreamOptions options;
    options.format = "raw";
    REQUIRE(stream.open(socket_path.path.c_str(), options) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && !active; ++i) std::this_thread::sleep_for(std::chrono::milliseconds(5));
    REQUIRE(active);
    const uint64_t previous = server.stream_generation();
    stream.close();
    for (int i = 0; i < 100 && active; ++i) std::this_thread::sleep_for(std::chrono::milliseconds(5));
    REQUIRE_FALSE(active);
    ScopedClient current(connect_raw_client(socket_path.path));
    REQUIRE(aico::write_uds_message(current, R"({"method":"video_stream","format":"raw"})", {}) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && !active; ++i) std::this_thread::sleep_for(std::chrono::milliseconds(5));
    REQUIRE(active);
    REQUIRE(server.stream_generation() != previous);
    server.publish_stream_frame(metadata(1, 1, "uyvy", 10), payload({1, 2}), {}, previous);
    CHECK_FALSE(fd_readable_within(current, 50));
    server.publish_stream_frame(metadata(1, 1, "uyvy", 20), payload({3, 4}), {}, server.stream_generation());
    std::vector<uint8_t> data;
    CHECK(read_response(current, &data).find("\"capture_ts_ns\":\"20\"") != std::string::npos);
    CHECK(data == payload({3, 4}));
    server.stop();
}

TEST_CASE("video subscription rejects invalid wire options before starting capture") {
    std::string option;
    SUBCASE("format must be a supported string") { option = R"("format":42)"; }
    SUBCASE("H264 rate is bounded") { option = R"("format":"h264","fps":31)"; }
    SUBCASE("H264 bitrate is bounded") { option = R"("format":"h264","bitrate":1)"; }
    SUBCASE("H265 rate is bounded") { option = R"("format":"h265","fps":31)"; }
    SUBCASE("H265 bitrate is bounded") { option = R"("format":"h265","bitrate":1)"; }
    SUBCASE("H265 cropping is rejected") { option = R"("format":"h265","crop_black":true)"; }
    SUBCASE("H264 cropping is rejected") { option = R"("format":"h264","crop_black":true)"; }
    SUBCASE("FPS must be positive") { option = R"("fps":0)"; }
    SUBCASE("FPS must be an integer") { option = R"("fps":1.5)"; }
    SUBCASE("timeout is bounded") { option = R"("timeout_ms":60001)"; }
    SUBCASE("quality must be numeric") { option = R"("quality":"80")"; }
    TempSocketPath socket_path;
    std::atomic<bool> active(false);
    std::atomic<int> starts(0);
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([&](bool enabled) { active = enabled; if (enabled) ++starts; });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    aico::UdsMessage response;
    REQUIRE(aico::uds_request_once(socket_path.path,
        R"({"method":"video_stream",)" + option + "}", {}, &response) == FrameServiceStatus::OK);
    CHECK(response.header_json.find("INTERNAL_ERROR") != std::string::npos);
    CHECK_FALSE(active.load());
    CHECK(starts.load() == 0);
    server.stop();
}

TEST_CASE("an unavailable video encoder releases its capture subscription") {
    TempSocketPath socket_path;
    std::atomic<bool> active(false);
    FrameServiceServer server(socket_path.path.c_str(), 1);
    server.set_stream_handler([&](bool enabled) { active = enabled; });
    server.set_state("RUNNING");
    REQUIRE(server.start() == FrameServiceStatus::OK);
    aico::FrameVideoStream stream;
    aico::VideoStreamOptions options;
    bool dma_available = true;
    options.timeout_ms = 150;
    SUBCASE("H264") { options.format = "h264"; }
    SUBCASE("H265") { options.format = "h265"; }
    SUBCASE("CPU-only frame is skipped until timeout") { options.format = "h264"; dma_available = false; }
    REQUIRE(stream.open(socket_path.path.c_str(), options) == FrameServiceStatus::OK);
    for (int i = 0; i < 100 && !active; ++i)
        std::this_thread::sleep_for(std::chrono::milliseconds(5));
    REQUIRE(active.load());
    auto frame = metadata(2, 2, "nv12", 100);
    frame.stride = 2;
    frame.bytes = 6;
    server.publish_stream_frame(frame, payload({0, 0, 0, 0, 128, 128}),
                                dma_available ? std::make_shared<RetainedImage>() : nullptr);
    FrameResult result;
    CHECK(stream.read_frame(&result) == (dma_available ? FrameServiceStatus::INTERNAL_ERROR : FrameServiceStatus::TIMEOUT));
    CHECK_FALSE(active.load());
    HealthResult health;
    FrameServiceClient client(socket_path.path.c_str());
    REQUIRE(client.health(&health) == FrameServiceStatus::OK);
    CHECK(health.active_video_streams == 0);
    server.stop();
}
