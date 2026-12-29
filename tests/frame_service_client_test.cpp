#include "doctest.h"
#include "frame_ipc.h"
#include "frame_service_client.h"
#include "temp_socket_path.h"
#include "uds_server.h"
#include <atomic>
#include <chrono>
#include <poll.h>
#include <signal.h>
#include <spawn.h>
#include <sys/wait.h>
#include <string>
#include <sys/socket.h>
#include <sys/un.h>
#include <thread>
#include <unistd.h>
#include <vector>

using aico::FrameResult;
using aico::FrameServiceClient;
using aico::FrameServiceStatus;
using aico::HealthResult;
using test_support::TempSocketPath;

namespace {

struct SingleReplyServer {
    TempSocketPath path;
    int server_fd;
    std::string reply_header;
    std::vector<uint8_t> reply_payload;
    std::string request_header;
    std::thread thread;

    SingleReplyServer(const std::string& header, const std::vector<uint8_t>& payload)
        : server_fd(-1), reply_header(header), reply_payload(payload) {
        server_fd = ::socket(AF_UNIX, SOCK_STREAM, 0);
        REQUIRE(server_fd >= 0);

        struct sockaddr_un addr;
        memset(&addr, 0, sizeof(addr));
        addr.sun_family = AF_UNIX;
        REQUIRE(path.path.size() < sizeof(addr.sun_path));
        strcpy(addr.sun_path, path.path.c_str());

        REQUIRE(::bind(server_fd, reinterpret_cast<struct sockaddr*>(&addr), sizeof(addr)) == 0);
        REQUIRE(::listen(server_fd, 1) == 0);

        thread = std::thread([this]() {
            int client_fd = ::accept(server_fd, nullptr, nullptr);
            if (client_fd < 0) return;
            aico::FrameIpcMessage request;
            if (aico::read_frame_message(client_fd, &request) == FrameServiceStatus::OK) {
                request_header = request.header_json;
                aico::write_frame_message(client_fd, reply_header, reply_payload);
            }
            ::close(client_fd);
        });
    }

    ~SingleReplyServer() {
        if (thread.joinable()) thread.join();
        if (server_fd >= 0) ::close(server_fd);
    }
};

}

TEST_CASE("FrameServiceClient health sends request and parses health response") {
    SingleReplyServer server(
        R"({"type":"response","method":"health","status":"OK","state":"RUNNING","capture_mode":"on_demand","latest_seq":42,"frame_age_ms":7,"ring_buffer_size":8,"ring_buffer_used":3,"consecutive_failures":0,"last_recovery_ts":"9007199254740993","avg_frame_serve_latency_ms":1.5})",
        std::vector<uint8_t>());
    FrameServiceClient client(server.path.path.c_str());
    HealthResult result;

    REQUIRE(client.health(&result) == FrameServiceStatus::OK);
    CHECK(server.request_header.find(R"("method":"health")") != std::string::npos);
    CHECK(result.state == "RUNNING");
    CHECK(result.capture_mode == "on_demand");
    CHECK(result.latest_seq == 42);
    CHECK(result.frame_age_ms == 7);
    CHECK(result.ring_buffer_size == 8);
    CHECK(result.ring_buffer_used == 3);
    CHECK(result.last_recovery_ts == 9007199254740993ull);
    CHECK(result.avg_frame_serve_latency_ms == doctest::Approx(1.5));
}

TEST_CASE("FrameServiceClient latest_frame sends since and timeout and parses payload") {
    std::vector<uint8_t> payload = {1, 2, 3, 4};
    SingleReplyServer server(
        R"({"type":"response","method":"latest_frame","status":"OK","frame":{"seq":11,"capture_ts_ns":99,"width":2,"height":1,"pixel_format":"uyvy","stride":4,"bytes":4,"stale":false}})",
        payload);
    FrameServiceClient client(server.path.path.c_str());
    FrameResult result;

    REQUIRE(client.latest_frame(10, 5000, &result) == FrameServiceStatus::OK);
    CHECK(server.request_header.find(R"("method":"latest_frame")") != std::string::npos);
    CHECK(server.request_header.find(R"("since_seq":"10")") != std::string::npos);
    CHECK(server.request_header.find(R"("timeout_ms":5000)") != std::string::npos);
    CHECK(result.metadata.seq == 11);
    CHECK(result.metadata.width == 2);
    CHECK(result.metadata.height == 1);
    CHECK(result.metadata.pixel_format == "uyvy");
    CHECK(result.data == payload);
}

TEST_CASE("FrameServiceClient encodes outbound uint64 frame ids as JSON strings") {
    SingleReplyServer latest_server(
        R"({"type":"error","method":"latest_frame","status":"NO_NEW_FRAME"})",
        std::vector<uint8_t>());
    FrameServiceClient latest_client(latest_server.path.path.c_str());
    FrameResult latest_result;

    CHECK(latest_client.latest_frame(9007199254740993ull, 0, &latest_result) == FrameServiceStatus::NO_NEW_FRAME);
    CHECK(latest_server.request_header.find(R"("since_seq":"9007199254740993")") != std::string::npos);

    SingleReplyServer get_server(
        R"({"type":"error","method":"get_frame","status":"FRAME_NOT_FOUND"})",
        std::vector<uint8_t>());
    FrameServiceClient get_client(get_server.path.path.c_str());
    FrameResult get_result;

    CHECK(get_client.get_frame(9007199254740995ull, &get_result) == FrameServiceStatus::FRAME_NOT_FOUND);
    CHECK(get_server.request_header.find(R"("seq":"9007199254740995")") != std::string::npos);
}

TEST_CASE("FrameServiceClient preserves large uint64 metadata encoded as JSON strings") {
    std::vector<uint8_t> payload = {1};
    SingleReplyServer server(
        R"({"type":"response","method":"latest_frame","status":"OK","frame":{"seq":"9007199254740993","capture_ts_ns":"1844674407370955161","width":1,"height":1,"pixel_format":"uyvy","stride":2,"bytes":"1","stale":false}})",
        payload);
    FrameServiceClient client(server.path.path.c_str());
    FrameResult result;

    REQUIRE(client.latest_frame(0, 0, &result) == FrameServiceStatus::OK);
    CHECK(result.metadata.seq == 9007199254740993ull);
    CHECK(result.metadata.capture_ts_ns == 1844674407370955161ull);
    CHECK(result.metadata.bytes == 1);
}

TEST_CASE("FrameServiceClient list_frames preserves large uint64 metadata without payload") {
    SingleReplyServer server(
        R"({"type":"response","method":"list_frames","status":"OK","frames":[{"seq":"9007199254740993","capture_ts_ns":"1844674407370955161","width":1,"height":1,"pixel_format":"uyvy","stride":2,"bytes":"9007199254740995"}]})",
        std::vector<uint8_t>());
    FrameServiceClient client(server.path.path.c_str());
    aico::FrameListResult result;

    REQUIRE(client.list_frames(1, &result) == FrameServiceStatus::OK);
    REQUIRE(result.frames.size() == 1);
    CHECK(result.frames[0].seq == 9007199254740993ull);
    CHECK(result.frames[0].capture_ts_ns == 1844674407370955161ull);
    CHECK(result.frames[0].bytes == 9007199254740995ull);
}

TEST_CASE("FrameServiceClient list_frames skips malformed frame entries") {
    SingleReplyServer server(
        R"({"type":"response","method":"list_frames","status":"OK","frames":[null,{"seq":"7","capture_ts_ns":"8","width":1,"height":1,"pixel_format":"uyvy","stride":2,"bytes":"2"}]})",
        std::vector<uint8_t>());
    FrameServiceClient client(server.path.path.c_str());
    aico::FrameListResult result;

    REQUIRE(client.list_frames(2, &result) == FrameServiceStatus::OK);
    REQUIRE(result.frames.size() == 1);
    CHECK(result.frames[0].seq == 7);
}

TEST_CASE("FrameServiceClient parses plane metadata") {
    std::vector<uint8_t> payload = {1, 2, 3, 4};
    SingleReplyServer server(
        R"({"type":"response","method":"latest_frame","status":"OK","frame":{"seq":1,"capture_ts_ns":2,"width":2,"height":1,"pixel_format":"nv12","stride":2,"bytes":4,"planes":[{"offset":0,"stride":2,"bytes":2},{"offset":2,"stride":2,"bytes":2}],"stale":false}})",
        payload);
    FrameServiceClient client(server.path.path.c_str());
    FrameResult result;

    REQUIRE(client.latest_frame(0, 0, &result) == FrameServiceStatus::OK);
    REQUIRE(result.metadata.planes.size() == 2);
    CHECK(result.metadata.planes[0].offset == 0);
    CHECK(result.metadata.planes[0].stride == 2);
    CHECK(result.metadata.planes[0].bytes == 2);
    CHECK(result.metadata.planes[1].offset == 2);
    CHECK(result.metadata.planes[1].stride == 2);
    CHECK(result.metadata.planes[1].bytes == 2);
}

TEST_CASE("FrameServiceClient rejects frame response with mismatched payload size") {
    std::vector<uint8_t> payload = {1, 2};
    SingleReplyServer server(
        R"({"type":"response","method":"latest_frame","status":"OK","frame":{"seq":1,"capture_ts_ns":2,"width":2,"height":1,"pixel_format":"uyvy","stride":4,"bytes":4,"stale":false}})",
        payload);
    FrameServiceClient client(server.path.path.c_str());
    FrameResult result;

    CHECK(client.latest_frame(0, 0, &result) == FrameServiceStatus::TRANSPORT_ERROR);
}

TEST_CASE("FrameServiceClient distinguishes malformed JSON from service errors") {
    const struct {
        const char* header;
        FrameServiceStatus expected;
    } cases[] = {
        {"not JSON", FrameServiceStatus::TRANSPORT_ERROR},
        {R"({"status":"UNKNOWN_STATUS"})", FrameServiceStatus::INTERNAL_ERROR},
        {R"({"type":"error","method":"latest_frame","status":"SERVICE_RECOVERING","message":"recovering"})",
         FrameServiceStatus::SERVICE_RECOVERING},
    };
    for (const auto& test : cases) {
        CAPTURE(std::string(test.header));
        SingleReplyServer server(test.header, {});
        FrameServiceClient client(server.path.path.c_str());
        FrameResult result;
        CHECK(client.latest_frame(0, 0, &result) == test.expected);
    }
}

TEST_CASE("FrameServiceClient returns transport error when socket is unavailable") {
    TempSocketPath path;
    FrameServiceClient client(path.path.c_str());
    HealthResult result;

    CHECK(client.health(&result) == FrameServiceStatus::TRANSPORT_ERROR);
}

TEST_CASE("FrameVideoStream rejects malformed frame payloads and closes the connection") {
    SingleReplyServer server(
        R"({"type":"response","method":"video_stream","status":"OK","frame":{"seq":"9007199254740993","bytes":"4"}})",
        {1, 2});
    aico::FrameVideoStream stream;
    REQUIRE(stream.open(server.path.path.c_str()) == FrameServiceStatus::OK);
    FrameResult result;
    CHECK(stream.read_frame(&result) == FrameServiceStatus::TRANSPORT_ERROR);
    CHECK(stream.read_frame(&result) == FrameServiceStatus::TRANSPORT_ERROR);
}

TEST_CASE("FrameVideoStream validates bounded subscription options") {
    aico::FrameVideoStream stream;
    aico::VideoStreamOptions options;
    SUBCASE("unsupported format") { options.format = "av1"; }
    SUBCASE("H264 excessive fps") { options.format = "h264"; options.fps = 31; }
    SUBCASE("H265 excessive fps") { options.format = "h265"; options.fps = 31; }
    SUBCASE("H265 crop") { options.format = "h265"; options.crop_black = true; }
    SUBCASE("H264 crop") { options.format = "h264"; options.crop_black = true; }
    SUBCASE("excessive bitrate") { options.bitrate = 20000001; }
    SUBCASE("zero bitrate") { options.bitrate = 0; }
    SUBCASE("zero fps") { options.fps = 0; }
    SUBCASE("excessive fps") { options.fps = 61; }
    SUBCASE("excessive timeout") { options.timeout_ms = 60001; }
    SUBCASE("excessive quality") { options.quality = 101; }
    CHECK(stream.open("/unused", options) == FrameServiceStatus::INTERNAL_ERROR);
}

extern char** environ;

TEST_CASE("video-stream CLI writes only JPEG payloads and stops after its duration") {
    TempSocketPath path;
    std::atomic<int> sent(0);
    aico::UdsServer server(path.path.c_str(), [&](const aico::UdsMessage&, int fd) {
        for (int i = 0; i < 30; ++i) {
            if (aico::write_uds_message(fd,
                R"({"type":"response","method":"video_stream","status":"OK","frame":{"seq":"1","pixel_format":"jpeg","bytes":"4"}})",
                {0xff, 0xd8, 0xff, 0xd9}) != FrameServiceStatus::OK) break;
            ++sent;
            std::this_thread::sleep_for(std::chrono::milliseconds(50));
        }
    });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    FILE* output = tmpfile();
    REQUIRE(output != nullptr);
    posix_spawn_file_actions_t actions;
    REQUIRE(posix_spawn_file_actions_init(&actions) == 0);
    REQUIRE(posix_spawn_file_actions_adddup2(&actions, fileno(output), STDOUT_FILENO) == 0);
    const char* args[] = {AICO_FRAME_CLI_PATH, "--socket", path.path.c_str(),
        "video-stream", "--seconds", "1", "--fps", "20", nullptr};
    pid_t pid;
    const int result = posix_spawn(&pid, args[0], &actions, nullptr,
                                   const_cast<char**>(args), environ);
    posix_spawn_file_actions_destroy(&actions);
    REQUIRE(result == 0);
    int status = 0;
    REQUIRE(waitpid(pid, &status, 0) == pid);
    REQUIRE(WIFEXITED(status));
    CHECK(WEXITSTATUS(status) == 0);
    rewind(output);
    std::vector<uint8_t> bytes(1024);
    const size_t size = fread(bytes.data(), 1, bytes.size(), output);
    CHECK(size >= 8);
    CHECK(size % 4 == 0);
    for (size_t i = 0; i + 3 < size; i += 4) {
        CHECK(bytes[i] == 0xff);
        CHECK(bytes[i + 1] == 0xd8);
        CHECK(bytes[i + 2] == 0xff);
        CHECK(bytes[i + 3] == 0xd9);
    }
    CHECK(sent.load() < 30);
    fclose(output);
    server.stop();
}

TEST_CASE("video-stream CLI observes duration and stop signals while stdout is stalled") {
    bool terminate = false;
    SUBCASE("duration expires") {}
    SUBCASE("SIGTERM stops a blocked frame write") { terminate = true; }
    TempSocketPath path;
    std::vector<uint8_t> frame(512 * 1024, 128);
    frame[0] = frame[frame.size() - 2] = 0xff;
    frame[1] = 0xd8;
    frame.back() = 0xd9;
    aico::UdsServer server(path.path.c_str(), [&](const aico::UdsMessage&, int fd) {
        aico::write_uds_message(fd,
            R"({"type":"response","method":"video_stream","status":"OK","frame":{"seq":"1","pixel_format":"jpeg","bytes":"524288"}})",
            frame);
    });
    REQUIRE(server.start() == FrameServiceStatus::OK);
    int output[2];
    REQUIRE(::pipe(output) == 0);
    posix_spawn_file_actions_t actions;
    REQUIRE(posix_spawn_file_actions_init(&actions) == 0);
    REQUIRE(posix_spawn_file_actions_adddup2(&actions, output[1], STDOUT_FILENO) == 0);
    REQUIRE(posix_spawn_file_actions_addclose(&actions, output[0]) == 0);
    REQUIRE(posix_spawn_file_actions_addclose(&actions, output[1]) == 0);
    const char* args[] = {AICO_FRAME_CLI_PATH, "--socket", path.path.c_str(),
                          "video-stream", "--seconds", terminate ? "10" : "1", nullptr};
    pid_t pid;
    const int result = posix_spawn(&pid, args[0], &actions, nullptr,
                                   const_cast<char**>(args), environ);
    posix_spawn_file_actions_destroy(&actions);
    ::close(output[1]);
    REQUIRE(result == 0);
    struct pollfd reader = {output[0], POLLIN, 0};
    CHECK(::poll(&reader, 1, 1500) == 1);
    CHECK((reader.revents & POLLIN) != 0);
    if (terminate) CHECK(::kill(pid, SIGTERM) == 0);
    const auto deadline = std::chrono::steady_clock::now() + std::chrono::seconds(3);
    int status = 0;
    pid_t exited;
    do {
        exited = ::waitpid(pid, &status, WNOHANG);
        if (exited != 0) break;
        std::this_thread::sleep_for(std::chrono::milliseconds(10));
    } while (std::chrono::steady_clock::now() < deadline);
    if (exited == 0) {
        ::kill(pid, SIGKILL);
        ::waitpid(pid, &status, 0);
    }
    ::close(output[0]);
    CHECK(exited == pid);
    CHECK(WIFEXITED(status));
    if (WIFEXITED(status)) CHECK(WEXITSTATUS(status) == 0);
    server.stop();
}
