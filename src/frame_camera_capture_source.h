#pragma once

#include "aico_sdk.h"
#include "frame_capture_manager.h"
#include "frame_dma_buffer.h"
#include "rk628_signal_diagnostics.h"
#include <string>

namespace aico {

class FrameCameraCaptureSource : public FrameCaptureSource {
public:
    explicit FrameCameraCaptureSource(const CameraConfig& config);

    bool open() override;
    bool pause() override;
    bool resume() override;
    bool capture(CapturedFrame* frame) override;
    bool capture_stream(CapturedFrame* frame) override;
    bool pause_for_rearm() override;
    bool discard() override;
    void close() override;

private:
    static std::string detect_hdmi_subdev(std::string* name);
    void sync_config_strings();
    bool fill_metadata(const VideoFrame& video_frame, size_t bytes, CapturedFrame* frame);
    void log_signal_snapshot(const char* phase, int capture_errno);

    CameraConfig config_;
    std::string device_name_;
    std::string requested_format_;
    bool downsample_nv16_;
    bool fixed_lt7911d_ = false;
    std::string output_format_;
    std::string subdev_device_;
    std::string edid_path_;
    std::string prepared_mode_subdev_;
    std::string signal_regmap_directory_;
    Rk628SignalSnapshot signal_baseline_;
    bool signal_baseline_valid_ = false;
    bool auto_subdev_;
    bool auto_edid_;
    bool auto_force_trigger_pending_;
    bool periodic_force_enabled_;
    unsigned int tc_open_attempts_;
    uint64_t open_attempts_;
    bool force_trigger_pending_;
    int lock_fd_;
    CameraCapture camera_;
    FrameDmaPool dma_pool_;
};

}  // namespace aico
