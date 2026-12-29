#include "doctest.h"
#include "camera_hdmi.h"
#include "frame_camera_capture_source.h"
#include <cerrno>
#include <cstdlib>
#include <unistd.h>

namespace {
struct Bridge {
    std::string events;
    int fd = -1;
    int pending = 0;
    bool streaming = false;
    bool fail_clear = false;
    bool fail_resume = false;
} bridge;
}

// Link the real capture source against a camera and HDMI bridge without
// requiring the Rockit runtime or a host video device.
namespace aico {
int push_edid(int fd, const CameraConfig&) {
    CHECK(bridge.fd == -1);
    bridge.fd = fd;
    bridge.events += "set ";
    return 0;
}
bool clear_edid(int fd, const char*) {
    CHECK_FALSE(bridge.streaming);
    CHECK(fd == bridge.fd);
    bridge.events += "clear ";
    if (bridge.fail_clear) {
        errno = EIO;
        return false;
    }
    bridge.fd = -1;
    return true;
}
int query_and_set_timings(int fd, const char*, v4l2_dv_timings* timings) {
    CHECK(fd == bridge.fd);
    if (bridge.pending > 0) {
        --bridge.pending;
        bridge.events += "training ";
        errno = ENOLCK;
        return -1;
    }
    timings->bt.width = 1920;
    timings->bt.height = 1080;
    bridge.events += "lock ";
    return 0;
}
bool timings_match_request(const CameraConfig&, const v4l2_dv_timings&) { return true; }

class CameraCaptureImpl {};
CameraCapture::CameraCapture() = default;
CameraCapture::~CameraCapture() = default;
bool CameraCapture::init(const CameraConfig& config) {
    CHECK_FALSE(config.enable_hdmi_sync);
    bridge.events += "init ";
    bridge.streaming = true;
    return true;
}
bool CameraCapture::resume() {
    bridge.events += "resume ";
    bridge.streaming = !bridge.fail_resume;
    return bridge.streaming;
}
bool CameraCapture::pause() {
    if (bridge.streaming) bridge.events += "off ";
    bridge.streaming = false;
    return true;
}
void CameraCapture::stop() { pause(); }
bool CameraCapture::capture_frame_timeout(VideoFrame&, std::vector<uint8_t>&, int, bool) { return false; }
bool CameraCapture::discard_frame_timeout(int) { return false; }
bool CameraCapture::get_frame_timeout(VideoFrame&, int) { return false; }
void CameraCapture::release_frame() {}
int CameraCapture::frame_dma_fd() { return -1; }
bool frame_dma_capture_enabled() { return false; }
FrameDmaPool::FrameDmaPool() = default;
FrameDmaPool::~FrameDmaPool() = default;
void FrameDmaPool::reset() {}
std::shared_ptr<const FrameImage> FrameDmaPool::copy_frame(const VideoFrame&, int, bool) { return {}; }
}  // namespace aico

TEST_CASE("Frame camera owns EDID only during negotiation and capture") {
    bridge = Bridge();
    char path[] = "/tmp/aico-frame-camera-XXXXXX";
    const int fd = mkstemp(path);
    REQUIRE(fd >= 0);
    close(fd);
    aico::CameraConfig config;
    config.device_name = path;
    config.subdev_device = path;
    config.edid_path = "custom.hex";
    const auto demand = [](int) { return true; };
    bridge.pending = 1;
    SUBCASE("sync disabled") {
        config.enable_hdmi_sync = false;
        aico::FrameCameraCaptureSource source(config);
        REQUIRE(source.open(demand));
        REQUIRE(source.pause());
        REQUIRE(source.resume(demand));
        source.close();
        CHECK(bridge.events == "init off resume off ");
    }
    SUBCASE("managed EDID") {
        aico::FrameCameraCaptureSource source(config);
        CHECK(bridge.events.empty());
        SUBCASE("resume and close re-negotiate and withdraw exactly once") {
            REQUIRE(source.open(demand));
            REQUIRE(source.pause());
            CHECK(bridge.events == "set training lock init off clear ");
            REQUIRE(source.resume(demand));
            source.close();
            CHECK(bridge.events == "set training lock init off clear set lock resume off clear ");
        }
        SUBCASE("demand expires during training") {
            CHECK_FALSE(source.open([](int delay) { return delay == 0; }));
            CHECK(errno == ECANCELED);
            source.close();
            CHECK(bridge.events == "set training clear ");
        }
        SUBCASE("failed STREAMON rolls back the new EDID") {
            REQUIRE(source.open(demand));
            REQUIRE(source.pause());
            bridge.fail_resume = true;
            CHECK_FALSE(source.resume(demand));
            CHECK(bridge.fd == -1);
            source.close();
            CHECK(bridge.events == "set training lock init off clear set lock resume clear ");
        }
        SUBCASE("a failed clear is retried before relinquishing ownership") {
            REQUIRE(source.open(demand));
            bridge.fail_clear = true;
            CHECK_FALSE(source.pause());
            CHECK_FALSE(source.close());
            CHECK(bridge.events == "set training lock init off clear clear ");
            aico::FrameCameraCaptureSource contender(config);
            CHECK_FALSE(contender.open(demand));
            bridge.fail_clear = false;
            REQUIRE(source.close());
            CHECK(bridge.events == "set training lock init off clear clear clear ");
            REQUIRE(contender.open(demand));
            REQUIRE(contender.close());
        }
    }
    unlink(path);
}
