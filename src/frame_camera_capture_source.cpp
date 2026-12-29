#include "frame_camera_capture_source.h"
#include "aico_log.h"
#include "camera_hdmi.h"
#include "rk628_hdmi_mode.h"
#include "frame_service_defaults.h"
#include "frame_layout.h"
#include "frame_jpeg_encoder.h"
#include <algorithm>
#include <chrono>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <limits>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <unistd.h>

namespace aico {

static std::string subdev_sysfs_device_path(const std::string& subdev_device) {
    const char* basename = strrchr(subdev_device.c_str(), '/');
    basename = basename ? basename + 1 : subdev_device.c_str();
    if (basename[0] == '\0') {
        return std::string();
    }

    char link_path[PATH_MAX];
    snprintf(link_path, sizeof(link_path), "/sys/class/video4linux/%s/device", basename);
    char resolved[PATH_MAX];
    if (!realpath(link_path, resolved)) {
        return std::string();
    }
    return resolved;
}

FrameCameraCaptureSource::FrameCameraCaptureSource(const CameraConfig& config)
    : config_(config),
      device_name_(config.device_name ? config.device_name : "/dev/video0"),
      requested_format_(config.pixel_format ? config.pixel_format : "auto"),
      downsample_nv16_(false),
      subdev_device_(config.subdev_device && strcmp(config.subdev_device, "auto") != 0
                         ? config.subdev_device : ""),
      edid_path_(config.edid_path ? config.edid_path : ""),
      auto_subdev_(!config.subdev_device || strcmp(config.subdev_device, "auto") == 0),
      auto_edid_(!config.edid_path),
      open_attempts_(0),
      lock_fd_(-1) {
    sync_config_strings();
}

FrameCameraCaptureSource::~FrameCameraCaptureSource() {
    if (lock_fd_ >= 0 && !close()) {
        AICO_LOG_ERROR("hdmi", "edid_clear_abandoned", "subdev=%s", subdev_device_.c_str());
        ::close(edid_fd_);
        ::close(lock_fd_);
    }
}

std::string FrameCameraCaptureSource::detect_hdmi_subdev(std::string* name) {
    if (name) {
        name->clear();
    }
    DIR* directory = opendir("/sys/class/video4linux");
    if (!directory) {
        return std::string();
    }

    std::string result;
    struct dirent* entry = nullptr;
    while ((entry = readdir(directory)) != nullptr) {
        if (strncmp(entry->d_name, "v4l-subdev", 10) != 0) {
            continue;
        }
        char name_path[256];
        snprintf(name_path, sizeof(name_path), "/sys/class/video4linux/%s/name", entry->d_name);
        FILE* file = fopen(name_path, "r");
        if (!file) {
            continue;
        }
        char buffer[256] = {};
        if (!fgets(buffer, sizeof(buffer), file)) {
            fclose(file);
            continue;
        }
        fclose(file);
        buffer[strcspn(buffer, "\r\n")] = '\0';
        if (!strstr(buffer, "rk628-csi") && !strstr(buffer, "tc358743")) {
            continue;
        }
        result = std::string("/dev/") + entry->d_name;
        if (name) {
            *name = buffer;
        }
        break;
    }
    closedir(directory);
    return result;
}

void FrameCameraCaptureSource::sync_config_strings() {
    config_.device_name = device_name_.c_str();
    config_.pixel_format = downsample_nv16_ ? "nv16" : output_format_.c_str();
    config_.subdev_device = auto_subdev_ && subdev_device_.empty()
        ? nullptr : subdev_device_.c_str();
    config_.edid_path = edid_path_.empty() ? nullptr : edid_path_.c_str();
}

bool FrameCameraCaptureSource::open(const WaitForSignal& wait) {
    if (edid_fd_ >= 0 && !close()) return false;
    const uint64_t open_attempt = ++open_attempts_;
    const std::chrono::steady_clock::time_point open_started =
        std::chrono::steady_clock::now();
    AICO_LOG_INFO("camera_source", "open_started",
                   "attempt=%llu video_device=%s configured_subdev=%s auto_subdev=%d requested_format=%s width=%d height=%d",
                   static_cast<unsigned long long>(open_attempt),
                   device_name_.c_str(), subdev_device_.c_str(),
                   auto_subdev_ ? 1 : 0, requested_format_.c_str(),
                   config_.width, config_.height);
    std::string bridge_name;
    if (auto_subdev_) {
        subdev_device_ = detect_hdmi_subdev(&bridge_name);
        if (subdev_device_.empty()) {
            AICO_LOG_WARN("hdmi", "bridge_not_ready",
                           "attempt=%llu frame capture will retry until an HDMI bridge appears",
                           static_cast<unsigned long long>(open_attempt));
            const uint64_t elapsed_ms = static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::milliseconds>(
                    std::chrono::steady_clock::now() - open_started).count());
            AICO_LOG_WARN("camera_source", "open_completed",
                           "attempt=%llu ok=0 phase=bridge_discovery elapsed_ms=%llu",
                           static_cast<unsigned long long>(open_attempt),
                           static_cast<unsigned long long>(elapsed_ms));
            return false;
        }
    } else {
        char name_path[256];
        snprintf(name_path, sizeof(name_path), "/sys/class/video4linux/%s/name",
                 strrchr(subdev_device_.c_str(), '/')
                     ? strrchr(subdev_device_.c_str(), '/') + 1 : subdev_device_.c_str());
        FILE* file = fopen(name_path, "r");
        if (file) {
            char buffer[256] = {};
            if (fgets(buffer, sizeof(buffer), file)) {
                buffer[strcspn(buffer, "\r\n")] = '\0';
                bridge_name = buffer;
            }
            fclose(file);
        }
    }
    const std::string mode = frame_service_capture_mode(requested_format_, bridge_name);
    downsample_nv16_ = mode == "nv16-to-nv12";
    output_format_ = downsample_nv16_ ? "nv12" : mode;
    const std::string bridge_sysfs_device =
        subdev_sysfs_device_path(subdev_device_);
    std::string signal_directory;
    if (bridge_name.find("rk628-csi") != std::string::npos && !bridge_sysfs_device.empty()) {
        signal_directory = "/sys/kernel/debug/regmap/" +
            bridge_sysfs_device.substr(bridge_sysfs_device.find_last_of('/') + 1) + "-hdmirx";
    }
    if (signal_directory != signal_regmap_directory_) {
        signal_baseline_ = Rk628SignalSnapshot();
        signal_baseline_valid_ = false;
        signal_regmap_directory_ = signal_directory;
    }
    AICO_LOG_INFO("camera_source", "bridge_selected",
                   "attempt=%llu subdev=%s bridge_name=%s sysfs_device=%s",
                   static_cast<unsigned long long>(open_attempt),
                   subdev_device_.c_str(),
                   bridge_name.empty() ? "unknown" : bridge_name.c_str(),
                   bridge_sysfs_device.empty() ? "unknown"
                                               : bridge_sysfs_device.c_str());

    const bool tc358743 = bridge_name.find("tc358743") != std::string::npos;
    rk628_mode_ = auto_edid_ && bridge_name.find("rk628-csi") != std::string::npos;
    manage_edid_ = config_.enable_hdmi_sync &&
        (rk628_mode_ || tc358743 || !auto_edid_ || config_.force_trigger);
    if (auto_edid_) {
        edid_path_.clear();
        if (tc358743) {
            const char* profile = getenv("FRAME_SERVICE_TC358743_EDID");
            const char* default_edid = "/usr/share/aico/edid/hdmi_1080p30_cta.hex";
            if (profile && *profile) edid_path_ = profile;
            else if (access(default_edid, R_OK) == 0) edid_path_ = default_edid;
        }
    }
    // Never let a timing failure trigger a second, untracked EDID write.
    config_.allow_edid_fallback = false;
    sync_config_strings();

    AICO_LOG_INFO("camera_source", "policy_resolved",
                   "attempt=%llu bridge_name=%s force_trigger=%d manage_edid=%d edid_path=%s",
                   static_cast<unsigned long long>(open_attempt),
                   bridge_name.empty() ? "unknown" : bridge_name.c_str(),
                   config_.force_trigger ? 1 : 0,
                   manage_edid_ ? 1 : 0,
                   edid_path_.empty() ? "" : edid_path_.c_str());

    // Keep device ownership inside the recoverable capture source.  If
    // /dev/video0 is temporarily absent or held by a diagnostic process, the
    // IPC service remains alive and the manager retries instead of terminating
    // the entire systemd service.
    if (lock_fd_ < 0) {
        AICO_LOG_INFO("camera", "device_lock_open_started",
                       "attempt=%llu device=%s",
                       static_cast<unsigned long long>(open_attempt),
                       device_name_.c_str());
        const std::chrono::steady_clock::time_point lock_open_started =
            std::chrono::steady_clock::now();
        lock_fd_ = ::open(device_name_.c_str(), O_RDONLY | O_CLOEXEC);
        if (lock_fd_ < 0) {
            const int open_errno = errno;
            AICO_LOG_WARN("camera", "device_lock_open_pending",
                           "attempt=%llu device=%s errno=%d error=%s",
                           static_cast<unsigned long long>(open_attempt),
                           device_name_.c_str(), open_errno, strerror(open_errno));
            const uint64_t elapsed_ms = static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::milliseconds>(
                    std::chrono::steady_clock::now() - open_started).count());
            AICO_LOG_WARN("camera_source", "open_completed",
                           "attempt=%llu ok=0 phase=device_lock_open elapsed_ms=%llu errno=%d",
                           static_cast<unsigned long long>(open_attempt),
                           static_cast<unsigned long long>(elapsed_ms), open_errno);
            errno = open_errno;
            return false;
        }
        const uint64_t lock_open_elapsed_ms = static_cast<uint64_t>(
            std::chrono::duration_cast<std::chrono::milliseconds>(
                std::chrono::steady_clock::now() - lock_open_started).count());
        AICO_LOG_INFO("camera", "device_lock_open_completed",
                       "attempt=%llu device=%s fd=%d elapsed_ms=%llu",
                       static_cast<unsigned long long>(open_attempt),
                       device_name_.c_str(), lock_fd_,
                       static_cast<unsigned long long>(lock_open_elapsed_ms));
        if (flock(lock_fd_, LOCK_EX | LOCK_NB) < 0) {
            const int lock_errno = errno;
            AICO_LOG_WARN("camera", "device_lock_pending",
                           "attempt=%llu device=%s errno=%d error=%s",
                           static_cast<unsigned long long>(open_attempt),
                           device_name_.c_str(), lock_errno, strerror(lock_errno));
            ::close(lock_fd_);
            lock_fd_ = -1;
            const uint64_t elapsed_ms = static_cast<uint64_t>(
                std::chrono::duration_cast<std::chrono::milliseconds>(
                    std::chrono::steady_clock::now() - open_started).count());
            AICO_LOG_WARN("camera_source", "open_completed",
                           "attempt=%llu ok=0 phase=device_lock elapsed_ms=%llu errno=%d",
                           static_cast<unsigned long long>(open_attempt),
                           static_cast<unsigned long long>(elapsed_ms), lock_errno);
            errno = lock_errno;
            return false;
        }
    }

    AICO_LOG_INFO("camera_source", "camera_init_started",
                   "attempt=%llu video_device=%s subdev=%s pixel_format=%s",
                   static_cast<unsigned long long>(open_attempt),
                   device_name_.c_str(), subdev_device_.c_str(), config_.pixel_format);
    errno = 0;
    const bool opened = start_stream(false, wait);
    const int init_errno = opened ? 0 : errno;
    const uint64_t elapsed_ms = static_cast<uint64_t>(
        std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::steady_clock::now() - open_started).count());
    if (opened) {
        signal_baseline_valid_ = false;
        log_signal_snapshot("open", 0);
        AICO_LOG_INFO("camera_source", "open_completed",
                       "attempt=%llu ok=1 phase=ready elapsed_ms=%llu lock_fd=%d",
                       static_cast<unsigned long long>(open_attempt),
                       static_cast<unsigned long long>(elapsed_ms), lock_fd_);
    } else {
        log_signal_snapshot("open_failed", init_errno);
        close();
        AICO_LOG_WARN("camera_source", "open_completed",
                       "attempt=%llu ok=0 phase=camera_init elapsed_ms=%llu errno=%d error=%s",
                       static_cast<unsigned long long>(open_attempt),
                       static_cast<unsigned long long>(elapsed_ms), init_errno,
                       init_errno == 0 ? "not_set" : strerror(init_errno));
        errno = init_errno;
    }
    return opened;
}

bool FrameCameraCaptureSource::start_stream(bool resume, const WaitForSignal& wait) {
    if (!manage_edid_) {
        return resume ? camera_.resume() : camera_.init(config_);
    }
    if (!wait(0)) {
        errno = ECANCELED;
        return false;
    }

    // Retain the actual subdevice until STREAMOFF, even if its index changes.
    const int fd = ::open(subdev_device_.c_str(), O_RDWR | O_CLOEXEC);
    if (fd < 0) return false;
    const bool prepared = rk628_mode_
        ? prepare_rk628_hdmi_mode(fd, "/userdata/system/hdmi-mode", "/usr/share/aico/hdmi",
                                  config_.force_trigger)
        : push_edid(fd, config_) == 0;
    if (!prepared) {
        const int error = errno;
        ::close(fd);
        errno = error;
        return false;
    }
    edid_fd_ = fd;
    config_.force_trigger = false;

    // RK628 schedules training asynchronously after S_EDID. Retrying setup
    // instead of just the timing query would continually restart training.
    // Some Android sources take ~30 s. Shorter client deadlines interrupt
    // the wait as soon as the last request or subscription goes away.
    struct v4l2_dv_timings timings = {};
    int delay_ms = 100;
    const auto deadline = std::chrono::steady_clock::now() + std::chrono::seconds(40);
    while (query_and_set_timings(fd, config_.subdev_device, &timings) != 0) {
        if ((errno != ENOLCK && errno != ENOLINK && errno != EAGAIN && errno != ENODATA) ||
            std::chrono::steady_clock::now() >= deadline) {
            return false;
        }
        if (!wait(delay_ms)) {
            errno = ECANCELED;
            return false;
        }
        delay_ms = std::min(delay_ms * 2, 1000);
    }
    if (!timings_match_request(config_, timings)) {
        errno = ERANGE;
        return false;
    }
    // A missing input can block RK628 STREAMON for five PHY retries.
    // Check only after negotiation: no lock is normal while EDID is down.
    if (resume && signal_baseline_valid_) {
        Rk628SignalSnapshot signal;
        if (!read_rk628_signal_snapshot(signal_regmap_directory_, &signal) &&
            rk628_signal_absent(signal)) {
            if (!wait(30)) {
                errno = ECANCELED;
                return false;
            }
            if (!read_rk628_signal_snapshot(signal_regmap_directory_, &signal) &&
                rk628_signal_absent(signal)) {
                AICO_LOG_WARN("hdmi", "resume_no_signal", "skipping STREAMON: no lock or measured timing");
                errno = ENOLINK;
                return false;
            }
        }
    }
    if (!wait(0)) {
        errno = ECANCELED;
        return false;
    }
    if (resume && stream_width_ == timings.bt.width && stream_height_ == timings.bt.height) {
        return camera_.resume();
    }

    // Timing sync is complete. Map buffers for this input, not a previous
    // negotiation that may have returned a different resolution.
    CameraConfig synced = config_;
    synced.enable_hdmi_sync = false;
    stream_width_ = timings.bt.width;
    stream_height_ = timings.bt.height;
    synced.width = static_cast<int>(stream_width_);
    synced.height = static_cast<int>(stream_height_);
    return camera_.init(synced);
}

bool FrameCameraCaptureSource::withdraw_edid() {
    if (edid_fd_ < 0) return true;
    if (!clear_edid(edid_fd_, config_.subdev_device)) return false;
    ::close(edid_fd_);
    edid_fd_ = -1;
    return true;
}

bool FrameCameraCaptureSource::pause() {
    dma_pool_.reset();
    return camera_.pause() && withdraw_edid();
}

bool FrameCameraCaptureSource::resume(const WaitForSignal& wait) {
    if (!start_stream(true, wait)) {
        const int error = errno;
        withdraw_edid();
        errno = error;
        return false;
    }
    signal_baseline_valid_ = false;
    log_signal_snapshot("open", 0);
    return true;
}

bool FrameCameraCaptureSource::capture(CapturedFrame* frame) {
    if (!frame) {
        return false;
    }

    VideoFrame video_frame{};
    std::vector<uint8_t> buffer;
    if (!camera_.capture_frame_timeout(video_frame, buffer, 500, downsample_nv16_)) {
        log_signal_snapshot("capture_failed", errno);
        return false;
    }

    if (!fill_metadata(video_frame, buffer.size(), frame)) return false;
    frame->data.swap(buffer);
    return true;
}

bool FrameCameraCaptureSource::capture_stream(CapturedFrame* frame) {
    if (!frame || output_format_ != "nv12" || !frame_dma_capture_enabled())
        return capture(frame);
    VideoFrame video_frame{};
    // The receiver may have reset its lock registers by the end of a
    // 500 ms timeout. Sample only on a gap, never on healthy frames.
    const int first_wait = signal_baseline_valid_ ? 120 : 500;
    if (!camera_.get_frame_timeout(video_frame, first_wait)) {
        if (first_wait == 500 || errno != ETIMEDOUT) {
            log_signal_snapshot("capture_failed", errno);
            return false;
        }
        log_signal_snapshot("stream_gap", errno);
        if (!camera_.get_frame_timeout(video_frame, 500 - first_wait)) {
            log_signal_snapshot("capture_failed", errno);
            return false;
        }
    }
    frame->image = dma_pool_.copy_frame(video_frame, camera_.frame_dma_fd(), downsample_nv16_);
    bool ok = true;
    if (!frame->image) {
        const size_t readable = std::min<size_t>(video_frame.buffer_capacity, video_frame.length);
        ok = compact_nv12(static_cast<const uint8_t*>(video_frame.data), readable,
                           video_frame.width, video_frame.height, video_frame.stride, &frame->data,
                           downsample_nv16_ ? ChromaLayout::NV16 : ChromaLayout::NV12);
    }
    camera_.release_frame();
    const uint64_t bytes = static_cast<uint64_t>(video_frame.width) * video_frame.height * 3U / 2U;
    return ok && bytes <= std::numeric_limits<size_t>::max() &&
           fill_metadata(video_frame, static_cast<size_t>(bytes), frame);
}

bool FrameCameraCaptureSource::pause_for_rearm() {
    if (!signal_baseline_valid_) return false;
    const auto start = std::chrono::steady_clock::now();
    dma_pool_.reset();
    if (!camera_.pause()) return false;
    // RK628 serializes STREAMOFF with receiver retraining. Keep the V4L2
    // mappings only if the recovered timing matches the last good input.
    // Sample before withdrawing EDID, which drops the receiver lock.
    Rk628SignalSnapshot current;
    const int error = read_rk628_signal_snapshot(signal_regmap_directory_, &current);
    if (!withdraw_edid()) return false;
    const bool same_mode = !error && rk628_same_locked_mode(signal_baseline_, current);
    AICO_LOG_INFO("hdmi", "stream_rearm",
                   "same_mode=%d snapshot_errno=%d scdc_before=%#x scdc_after=%#x width=%u height=%u pause_ms=%lld",
                   same_mode ? 1 : 0, error, current.scdc_before, current.scdc_after,
                   current.width, current.height, static_cast<long long>(
                       std::chrono::duration_cast<std::chrono::milliseconds>(
                           std::chrono::steady_clock::now() - start).count()));
    return same_mode;
}

void FrameCameraCaptureSource::log_signal_snapshot(const char* phase, int capture_errno) {
    const int saved_errno = errno;
    if (!signal_regmap_directory_.empty()) {
        Rk628SignalSnapshot signal;
        const int error = read_rk628_signal_snapshot(signal_regmap_directory_, &signal);
        if (error) {
            AICO_LOG_WARN("hdmi", "signal_snapshot_unavailable",
                          "attempt=%llu phase=%s capture_errno=%d errno=%d error=%s",
                          static_cast<unsigned long long>(open_attempts_), phase,
                          capture_errno, error, strerror(error));
        } else {
            AICO_LOG_INFO("hdmi", "signal_snapshot",
                          "attempt=%llu phase=%s capture_errno=%d scdc_before=0x%x scdc_after=0x%x clock_lock=%u ch0_lock=%u ch1_lock=%u ch2_lock=%u measured_width=%u measured_height=%u htotal=%u vtotal=%u clock_count=%u avi_vic=%u baseline_valid=%d baseline_scdc=0x%x baseline_width=%u baseline_height=%u baseline_htotal=%u baseline_vtotal=%u baseline_clock_count=%u baseline_avi_vic=%u",
                          static_cast<unsigned long long>(open_attempts_), phase, capture_errno,
                          signal.scdc_before, signal.scdc_after,
                          (signal.scdc_after >> 8) & 1U, (signal.scdc_after >> 9) & 1U,
                          (signal.scdc_after >> 10) & 1U, (signal.scdc_after >> 11) & 1U,
                          signal.width, signal.height, signal.htotal, signal.vtotal,
                          signal.clock_count, signal.avi_vic, signal_baseline_valid_ ? 1 : 0,
                          signal_baseline_.scdc_after, signal_baseline_.width,
                          signal_baseline_.height, signal_baseline_.htotal, signal_baseline_.vtotal,
                          signal_baseline_.clock_count, signal_baseline_.avi_vic);
            if (strcmp(phase, "open") == 0) {
                signal_baseline_ = signal;
                signal_baseline_valid_ = true;
            }
        }
    }
    errno = saved_errno;
}

bool FrameCameraCaptureSource::fill_metadata(const VideoFrame& video_frame, size_t bytes,
                                            CapturedFrame* frame) {
    frame->metadata.capture_ts_ns = video_frame.timestamp * 1000ULL;
    frame->metadata.width = video_frame.width;
    frame->metadata.height = video_frame.height;
    frame->metadata.pixel_format = output_format_;
    frame->metadata.bytes = bytes;
    if (output_format_ == "nv12") {
        frame->metadata.stride = video_frame.width;
    } else if (video_frame.stride > 0) {
        frame->metadata.stride = video_frame.stride;
    } else if (output_format_ == "uyvy" || output_format_ == "yuyv" || output_format_ == "nv16") {
        frame->metadata.stride = video_frame.width * 2U;
    } else {
        frame->metadata.stride = video_frame.width;
    }
    frame->metadata.planes.clear();
    if (output_format_ == "nv12" || output_format_ == "nv16") {
        const uint64_t y_bytes_u64 = static_cast<uint64_t>(video_frame.width) *
            video_frame.height;
        const uint64_t uv_bytes_u64 = output_format_ == "nv12"
            ? y_bytes_u64 / 2U : y_bytes_u64;
        if (y_bytes_u64 > std::numeric_limits<uint32_t>::max() ||
            uv_bytes_u64 > std::numeric_limits<uint32_t>::max() ||
            y_bytes_u64 + uv_bytes_u64 > bytes) {
            AICO_LOG_ERROR("camera", "frame_layout_incomplete",
                            "format=%s width=%u height=%u bytes=%zu expected=%llu",
                            output_format_.c_str(), video_frame.width, video_frame.height,
                            bytes,
                            static_cast<unsigned long long>(y_bytes_u64 + uv_bytes_u64));
            return false;
        }
        const uint32_t y_bytes = static_cast<uint32_t>(y_bytes_u64);
        const uint32_t uv_bytes = static_cast<uint32_t>(uv_bytes_u64);
        FramePlaneMetadata y_plane;
        y_plane.offset = 0;
        y_plane.stride = video_frame.width;
        y_plane.bytes = y_bytes;
        frame->metadata.planes.push_back(y_plane);
        FramePlaneMetadata uv_plane;
        uv_plane.offset = y_bytes;
        uv_plane.stride = video_frame.width;
        uv_plane.bytes = uv_bytes;
        frame->metadata.planes.push_back(uv_plane);
    }
    return true;
}

bool FrameCameraCaptureSource::discard() {
    return camera_.discard_frame_timeout(500);
}

bool FrameCameraCaptureSource::close() {
    const std::chrono::steady_clock::time_point close_started =
        std::chrono::steady_clock::now();
    AICO_LOG_INFO("camera_source", "close_started",
                   "open_attempts=%llu lock_fd=%d",
                   static_cast<unsigned long long>(open_attempts_), lock_fd_);
    dma_pool_.reset();
    camera_.stop();
    if (!withdraw_edid()) {
        // Retain the video lock and the exact subdevice for another clear.
        // A removed device cannot be reached again through this descriptor.
        if (errno != ENODEV) return false;
        AICO_LOG_WARN("hdmi", "edid_device_removed", "subdev=%s", subdev_device_.c_str());
        ::close(edid_fd_);
        edid_fd_ = -1;
    }
    if (lock_fd_ >= 0) {
        ::close(lock_fd_);
        lock_fd_ = -1;
    }
    const uint64_t elapsed_ms = static_cast<uint64_t>(
        std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::steady_clock::now() - close_started).count());
    AICO_LOG_INFO("camera_source", "close_completed",
                   "elapsed_ms=%llu",
                   static_cast<unsigned long long>(elapsed_ms));
    return true;
}

}  // namespace aico
