#include "frame_camera_capture_source.h"
#include "aico_log.h"
#include "rk628_hdmi_mode.h"
#include "frame_service_defaults.h"
#include "frame_layout.h"
#include "lt7911d_frame_guard.h"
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
      auto_force_trigger_pending_(auto_subdev_),
      // Automatic discovery may need an occasional bounded HPD/EDID retry
      // while a hot-plugged source is settling.  An explicit --force-trigger
      // keeps its historical one-shot behaviour instead of silently turning
      // into a periodic EDID writer.
      periodic_force_enabled_(auto_subdev_),
      tc_open_attempts_(0),
      open_attempts_(0),
      force_trigger_pending_(config.force_trigger),
      lock_fd_(-1) {
    sync_config_strings();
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
        if (!strstr(buffer, "rk628-csi") && !strstr(buffer, "tc358743") &&
            !is_lt7911d_bridge(buffer)) {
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

bool FrameCameraCaptureSource::open() {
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
    config_.allow_edid_fallback = !periodic_force_enabled_;
    if (auto_subdev_) {
        subdev_device_ = detect_hdmi_subdev(&bridge_name);
        if (subdev_device_.empty()) {
            prepared_mode_subdev_.clear();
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

        // Keep the bridge-aware policy when the kernel registers the subdevice
        // after frame_service has already started.  RK628D uses its driver
        // EDID, while TC358743 needs the HPD/EDID renegotiation path.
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

    if (is_lt7911d_bridge(bridge_name)) {
        // Type-C negotiation and EDID live in the bridge MCU firmware.
        config_.force_trigger = false;
        config_.allow_edid_fallback = false;
    } else if (bridge_name.find("tc358743") != std::string::npos) {
        ++tc_open_attempts_;
        // Try HPD/EDID immediately and then at a bounded cadence.  This
        // handles a TC358743 that becomes usable only after the source is
        // plugged in, without writing the bridge on every recovery loop.
        const bool first_force = auto_force_trigger_pending_;
        auto_force_trigger_pending_ = false;
        const bool periodic_force = periodic_force_enabled_ &&
            (tc_open_attempts_ % 6U) == 1U;
        config_.force_trigger = force_trigger_pending_ || first_force || periodic_force;
        // A failed TC358743 timing probe must not silently fall through to an
        // EDID write on every recovery loop.  Only the bounded force attempt
        // below is allowed to perform that renegotiation.
        config_.allow_edid_fallback = false;
        if (edid_path_.empty()) {
            const char* default_edid = "/usr/share/aico/edid/hdmi_1080p30_cta.hex";
            if (access(default_edid, R_OK) == 0) {
                edid_path_ = default_edid;
            }
        }
    } else if (auto_subdev_) {
        auto_force_trigger_pending_ = false;
        config_.force_trigger = force_trigger_pending_;
        config_.allow_edid_fallback = false;
        if (auto_edid_ && bridge_name.find("rk628-csi") == std::string::npos) {
            edid_path_.clear();
        }
    } else {
        config_.force_trigger = force_trigger_pending_;
        config_.allow_edid_fallback = true;
    }
    if (config_.force_trigger) {
        config_.allow_edid_fallback = true;
    }
    sync_config_strings();

    const bool force_attempt = config_.force_trigger;
    AICO_LOG_INFO("camera_source", "policy_resolved",
                   "attempt=%llu bridge_name=%s force_trigger=%d allow_edid_fallback=%d edid_path=%s",
                   static_cast<unsigned long long>(open_attempt),
                   bridge_name.empty() ? "unknown" : bridge_name.c_str(),
                   config_.force_trigger ? 1 : 0,
                   config_.allow_edid_fallback ? 1 : 0,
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

    // Apply only after discovery and device ownership, including a bridge
    // registered after service startup. Recovery keeps the accepted EDID;
    // it must not repeatedly interrupt the source's negotiation.
    if (auto_edid_ && bridge_name.find("rk628-csi") != std::string::npos &&
        prepared_mode_subdev_ != subdev_device_) {
        const int fd = ::open(subdev_device_.c_str(), O_RDWR | O_CLOEXEC);
        const bool prepared = fd >= 0 && prepare_rk628_hdmi_mode(
            fd, "/userdata/system/hdmi-mode", "/usr/share/aico/hdmi", &edid_path_);
        const int prepare_errno = errno;
        if (fd >= 0) {
            ::close(fd);
        }
        if (!prepared) {
            ::close(lock_fd_);
            lock_fd_ = -1;
            errno = prepare_errno;
            return false;
        }
        prepared_mode_subdev_ = subdev_device_;
        sync_config_strings();
    }

    AICO_LOG_INFO("camera_source", "camera_init_started",
                   "attempt=%llu video_device=%s subdev=%s pixel_format=%s",
                   static_cast<unsigned long long>(open_attempt),
                   device_name_.c_str(), subdev_device_.c_str(), config_.pixel_format);
    CameraConfig capture_config = config_;
    fixed_lt7911d_ = is_lt7911d_bridge(bridge_name) && downsample_nv16_ &&
        Lt7911dFrameGuard::fixed_profile(subdev_device_.c_str());
    // The first frame after receiver restart is often the cleanest. The
    // fixed board validates it directly. Keep explicit service warm-ups.
    if (fixed_lt7911d_) capture_config.skip_frames = 0;
    errno = 0;
    const bool opened = camera_.init(capture_config);
    const int init_errno = opened ? 0 : errno;
    const uint64_t elapsed_ms = static_cast<uint64_t>(
        std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::steady_clock::now() - open_started).count());
    if (force_attempt) {
        // A failed force-trigger is recoverable.  Do not repeat HPD/EDID
        // writes on every retry; auto-subdevice periodically schedules another
        // bounded attempt for TC358743 when needed.
        force_trigger_pending_ = false;
    }
    if (opened) {
        force_trigger_pending_ = false;
        if (auto_subdev_) {
            auto_force_trigger_pending_ = false;
        }
    } else {
        ::close(lock_fd_);
        lock_fd_ = -1;
    }
    if (opened) {
        signal_baseline_valid_ = false;
        log_signal_snapshot("open", 0);
        AICO_LOG_INFO("camera_source", "open_completed",
                       "attempt=%llu ok=1 phase=ready elapsed_ms=%llu lock_fd=%d",
                       static_cast<unsigned long long>(open_attempt),
                       static_cast<unsigned long long>(elapsed_ms), lock_fd_);
    } else {
        log_signal_snapshot("open_failed", init_errno);
        AICO_LOG_WARN("camera_source", "open_completed",
                       "attempt=%llu ok=0 phase=camera_init elapsed_ms=%llu errno=%d error=%s",
                       static_cast<unsigned long long>(open_attempt),
                       static_cast<unsigned long long>(elapsed_ms), init_errno,
                       init_errno == 0 ? "not_set" : strerror(init_errno));
        errno = init_errno;
    }
    return opened;
}

bool FrameCameraCaptureSource::pause() {
    dma_pool_.reset();
    return camera_.pause();
}

bool FrameCameraCaptureSource::resume() {
    // On a previously locked RK628 a missing input can block STREAMON for
    // five PHY retries. Recheck before falling back to normal reopen/recovery.
    // Never gate initial capture or a receiver without working diagnostics.
    if (signal_baseline_valid_) {
        Rk628SignalSnapshot signal;
        if (!read_rk628_signal_snapshot(signal_regmap_directory_, &signal) &&
            rk628_signal_absent(signal)) {
            usleep(30000);
            if (!read_rk628_signal_snapshot(signal_regmap_directory_, &signal) &&
                rk628_signal_absent(signal)) {
                AICO_LOG_WARN("hdmi", "resume_no_signal", "skipping STREAMON: no lock or measured timing");
                errno = ENOLINK;
                return false;
            }
        }
    }
    return camera_.resume();
}

bool FrameCameraCaptureSource::capture(CapturedFrame* frame) {
    if (!frame) {
        return false;
    }

    VideoFrame video_frame{};
    std::vector<uint8_t> buffer;
    if (!camera_.capture_frame_timeout(video_frame, buffer, fixed_lt7911d_ ? 700 : 500,
                                       downsample_nv16_)) {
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
    // Give fixed-mode CSI a bounded interval to reacquire a complete frame.
    const int first_wait = fixed_lt7911d_ ? 1400 : (signal_baseline_valid_ ? 120 : 500);
    if (!camera_.get_frame_timeout(video_frame, first_wait)) {
        if (first_wait >= 500 || errno != ETIMEDOUT) {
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
    // Only the fixed profile guarantees the same format across a gap.
    // The manager permits one rearm after a previously successful frame.
    if (fixed_lt7911d_) return pause();
    if (!signal_baseline_valid_) return false;
    const auto start = std::chrono::steady_clock::now();
    if (!pause()) return false;
    // RK628 serializes STREAMOFF with receiver retraining. Keep the V4L2
    // mappings only if the recovered timing matches the last good input.
    Rk628SignalSnapshot current;
    const int error = read_rk628_signal_snapshot(signal_regmap_directory_, &current);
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

void FrameCameraCaptureSource::close() {
    const std::chrono::steady_clock::time_point close_started =
        std::chrono::steady_clock::now();
    AICO_LOG_INFO("camera_source", "close_started",
                   "open_attempts=%llu lock_fd=%d",
                   static_cast<unsigned long long>(open_attempts_), lock_fd_);
    dma_pool_.reset();
    camera_.stop();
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
}

}  // namespace aico
