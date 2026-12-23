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
    ~FrameCameraCaptureSource() override;

    bool open(const WaitForSignal& wait) override;
    bool pause() override;
    bool resume(const WaitForSignal& wait) override;
    bool capture(CapturedFrame* frame) override;
    bool capture_stream(CapturedFrame* frame) override;
    bool pause_for_rearm() override;
    bool discard() override;
    bool close() override;

private:
    static std::string detect_hdmi_subdev(std::string* name);
    void sync_config_strings();
    bool start_stream(bool resume, const WaitForSignal& wait);
    bool withdraw_edid();
    bool fill_metadata(const VideoFrame& video_frame, size_t bytes, CapturedFrame* frame);
    void log_signal_snapshot(const char* phase, int capture_errno);

    CameraConfig config_;
    std::string device_name_;
    std::string requested_format_;
    bool downsample_nv16_;
    std::string output_format_;
    std::string subdev_device_;
    std::string edid_path_;
    std::string signal_regmap_directory_;
    Rk628SignalSnapshot signal_baseline_;
    bool signal_baseline_valid_ = false;
    bool auto_subdev_;
    bool auto_edid_;
    bool rk628_mode_ = false;
    bool manage_edid_ = false;
    int edid_fd_ = -1;
    uint32_t stream_width_ = 0;
    uint32_t stream_height_ = 0;
    uint64_t open_attempts_;
    int lock_fd_;
    CameraCapture camera_;
    FrameDmaPool dma_pool_;
};

}  // namespace aico
