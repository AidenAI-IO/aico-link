#include "frame_service_server.h"
#include "aico_log.h"
#include "frame_jpeg_encoder.h"
#include "frame_video_encoder.h"
#include "frame_processing.h"
#include "frame_timing.h"
#include "frame_service_defaults.h"
#include "cJSON/cJSON.h"
#include "uds_message.h"
#include "ui_grounding/grounding_jpeg.h"
#include <algorithm>
#include <chrono>
#include <cmath>
#include <errno.h>
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/types.h>

namespace aico {

FrameServiceServer::FrameServiceServer(const char* socket_path, size_t ring_capacity,
                                       FrameDetector detector)
    : uds_server_(new UdsServer(socket_path ? socket_path : "",
                                [this](const UdsMessage& request, int fd) {
                                    handle_request(request, fd);
                                })),
      ring_(ring_capacity),
      detector_(std::move(detector)),
      state_("STARTING"),
      running_(false),
      active_video_streams_(0),
      active_capture_sessions_(0),
      stream_generation_(0),
      recovery_generation_(0),
      on_demand_latest_seq_(0),
      on_demand_capture_ts_ns_(0),
      avg_frame_serve_latency_ms_(0.0),
      serve_latency_samples_(0),
      avg_capture_copy_latency_ms_(0.0),
      capture_copy_latency_samples_(0),
      consecutive_failures_(0),
      last_recovery_ts_(0),
      capture_request_count_(0),
      active_payload_sends_(0),
      max_payload_sends_(1) {}

static uint64_t monotonic_ns() {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return static_cast<uint64_t>(ts.tv_sec) * 1000000000ULL + static_cast<uint64_t>(ts.tv_nsec);
}

struct PeerIdentity {
    PeerIdentity() : pid(-1), uid(-1), gid(-1), process_name("unknown") {}
    long pid;
    long uid;
    long gid;
    std::string process_name;
};

static PeerIdentity peer_identity(int fd) {
    PeerIdentity identity;
#if defined(__linux__) && defined(SO_PEERCRED)
    struct LinuxPeerCredentials {
        pid_t pid;
        uid_t uid;
        gid_t gid;
    } credentials;
    memset(&credentials, 0, sizeof(credentials));
    socklen_t length = sizeof(credentials);
    if (getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &credentials, &length) == 0 &&
        length == sizeof(credentials)) {
        identity.pid = static_cast<long>(credentials.pid);
        identity.uid = static_cast<long>(credentials.uid);
        identity.gid = static_cast<long>(credentials.gid);

        char path[64];
        snprintf(path, sizeof(path), "/proc/%ld/comm", identity.pid);
        FILE* comm = fopen(path, "r");
        if (comm) {
            char name[128] = {};
            if (fgets(name, sizeof(name), comm)) {
                name[strcspn(name, "\r\n")] = '\0';
                if (name[0] != '\0') {
                    identity.process_name = name;
                }
            }
            fclose(comm);
        }
    }
#else
    (void)fd;
#endif
    return identity;
}

FrameServiceServer::~FrameServiceServer() {
    stop();
}

static std::string u64_json(uint64_t value) {
    char buf[32];
    snprintf(buf, sizeof(buf), "\"%llu\"", static_cast<unsigned long long>(value));
    return buf;
}

static std::string escape_json(const std::string& text) {
    std::string out;
    for (size_t i = 0; i < text.size(); ++i) {
        char c = text[i];
        switch (c) {
        case '\\':
            out += "\\\\";
            break;
        case '"':
            out += "\\\"";
            break;
        case '\n':
            out += "\\n";
            break;
        case '\r':
            out += "\\r";
            break;
        case '\t':
            out += "\\t";
            break;
        default:
            if (static_cast<unsigned char>(c) < 0x20) {
                char buf[8];
                snprintf(buf, sizeof(buf), "\\u%04x", static_cast<unsigned char>(c));
                out += buf;
            } else {
                out.push_back(c);
            }
        }
    }
    return out;
}

static std::string frame_metadata_json(const FrameMetadata& metadata) {
    std::string json = "{\"seq\":" + u64_json(metadata.seq) +
                       ",\"capture_ts_ns\":" + u64_json(metadata.capture_ts_ns) +
                       ",\"width\":" + std::to_string(metadata.width) +
                       ",\"height\":" + std::to_string(metadata.height) +
                       ",\"pixel_format\":\"" + escape_json(metadata.pixel_format) + "\"" +
                       ",\"stride\":" + std::to_string(metadata.stride) +
                       ",\"bytes\":" + u64_json(metadata.bytes) +
                       ",\"stale\":" + (metadata.stale ? "true" : "false");
    if (metadata.active_width > 0 && metadata.active_height > 0) {
        json += ",\"active_x\":" + std::to_string(metadata.active_x) +
                ",\"active_y\":" + std::to_string(metadata.active_y) +
                ",\"active_width\":" + std::to_string(metadata.active_width) +
                ",\"active_height\":" + std::to_string(metadata.active_height);
        if (metadata.active_cached) json += ",\"active_cached\":true";
    }
    if (!metadata.planes.empty()) {
        json += ",\"planes\":[";
        for (size_t i = 0; i < metadata.planes.size(); ++i) {
            if (i > 0) json += ",";
            json += "{\"offset\":" + std::to_string(metadata.planes[i].offset) +
                    ",\"stride\":" + std::to_string(metadata.planes[i].stride) +
                    ",\"bytes\":" + std::to_string(metadata.planes[i].bytes) + "}";
        }
        json += "]";
    }
    if (metadata.source_width > 0 && metadata.source_height > 0) {
        json += ",\"source_width\":" + std::to_string(metadata.source_width) +
                ",\"source_height\":" + std::to_string(metadata.source_height);
    }
    if (metadata.crop_width > 0 && metadata.crop_height > 0) {
        json += ",\"crop_x\":" + std::to_string(metadata.crop_x) +
                ",\"crop_y\":" + std::to_string(metadata.crop_y) +
                ",\"crop_width\":" + std::to_string(metadata.crop_width) +
                ",\"crop_height\":" + std::to_string(metadata.crop_height);
    }
    json += "}";
    return json;
}

static uint64_t json_u64(cJSON* object, const char* key) {
    cJSON* item = cJSON_GetObjectItem(object, key);
    if (!item) return 0;
    if (item->type == cJSON_String && item->valuestring) {
        const char* value = item->valuestring;
        if (*value == '\0') return 0;
        for (const char* digit = value; *digit; ++digit) {
            if (*digit < '0' || *digit > '9') return 0;
        }
        errno = 0;
        char* end = nullptr;
        const unsigned long long parsed = strtoull(value, &end, 10);
        if (errno == ERANGE || end == value || *end != '\0') return 0;
        return static_cast<uint64_t>(parsed);
    }
    if (item->type == cJSON_Number) {
        const double value = item->valuedouble;
        // 2^64 is exactly representable as double; UINT64_MAX rounds up to it.
        if (!(value >= 0.0 && value < std::ldexp(1.0, 64)) ||
            std::floor(value) != value) return 0;
        return static_cast<uint64_t>(value);
    }
    return 0;
}

static uint32_t json_u32(cJSON* object, const char* key) {
    return static_cast<uint32_t>(json_u64(object, key));
}

static std::string json_string(cJSON* object, const char* key) {
    cJSON* item = cJSON_GetObjectItem(object, key);
    if (!item || item->type != cJSON_String || !item->valuestring) return std::string();
    return item->valuestring;
}

static bool json_bool(cJSON* object, const char* key) {
    cJSON* item = cJSON_GetObjectItem(object, key);
    return item && item->type == cJSON_True;
}

static std::string status_response(const char* method, FrameServiceStatus status) {
    return std::string("{\"type\":\"error\",\"method\":\"") + method +
           "\",\"status\":\"" + frame_service_status_to_string(status) + "\"}";
}

FrameServiceStatus FrameServiceServer::start() {
    std::lock_guard<std::mutex> lock(mutex_);
    if (running_) {
        return FrameServiceStatus::OK;
    }

    FrameServiceStatus status = uds_server_->start();
    if (status != FrameServiceStatus::OK) {
        return status;
    }
    running_ = true;
    return FrameServiceStatus::OK;
}

void FrameServiceServer::stop() {
    bool was_running = false;
    {
        std::lock_guard<std::mutex> lock(mutex_);
        was_running = running_;
        running_ = false;
    }
    if (was_running) {
        frame_cv_.notify_all();
        payload_cv_.notify_all();
    }
    uds_server_->stop();
}

FrameServiceStatus FrameServiceServer::append_frame(const FrameMetadata& metadata,
                                                    const uint8_t* data,
                                                    size_t bytes,
                                                    uint64_t* seq_out) {
    uint64_t started_ns = monotonic_ns();
    FrameServiceStatus status = ring_.append_frame(metadata, data, bytes, seq_out);
    if (status == FrameServiceStatus::OK) {
        record_capture_copy_latency(started_ns);
        {
            std::lock_guard<std::mutex> lock(mutex_);
            state_ = "RUNNING";
            consecutive_failures_ = 0;
        }
        frame_cv_.notify_all();
    }
    return status;
}

void FrameServiceServer::set_state(const std::string& state) {
    {
        std::lock_guard<std::mutex> lock(mutex_);
        if (state == "RECOVERING" && state_ != state) ++recovery_generation_;
        state_ = state;
    }
    frame_cv_.notify_all();
}

void FrameServiceServer::set_capture_handler(const CaptureHandler& handler) {
    std::lock_guard<std::mutex> lock(mutex_);
    capture_handler_ = handler;
}

void FrameServiceServer::set_stream_handler(const std::function<void(bool)>& handler) {
    std::lock_guard<std::mutex> lock(mutex_);
    stream_handler_ = handler;
}

void FrameServiceServer::publish_stream_frame(const FrameMetadata& metadata,
                                              std::vector<uint8_t>&& data,
                                              std::shared_ptr<const FrameImage> image, uint64_t generation) {
    std::shared_ptr<FrameBufferFrame> frame(new FrameBufferFrame());
    frame->metadata = metadata;
    frame->metadata.bytes = image ? metadata.bytes : data.size();
    frame->data = std::move(data);
    frame->image = std::move(image);
    {
        std::lock_guard<std::mutex> lock(mutex_);
        if (!running_ || !active_stream_handler_ ||
            (generation != 0 && generation != stream_generation_.load())) return;
        frame->metadata.seq = ++on_demand_latest_seq_;
        on_demand_capture_ts_ns_ = metadata.capture_ts_ns;
        stream_frame_ = frame;
        consecutive_failures_ = 0;
        state_ = "RUNNING";
    }
    frame_cv_.notify_all();
}

void FrameServiceServer::set_restart_handler(const std::function<void()>& handler) {
    std::lock_guard<std::mutex> lock(mutex_);
    restart_handler_ = handler;
}

void FrameServiceServer::invalidate_stream_frame() {
    std::lock_guard<std::mutex> lock(mutex_);
    // A same-mode rearm keeps subscriptions alive, but not their old bounds.
    invalidated_through_seq_ = on_demand_latest_seq_;
    stream_frame_.reset();
}

void FrameServiceServer::record_recovery(const std::string& error, bool count_failure) {
    {
        std::lock_guard<std::mutex> lock(mutex_);
        state_ = "RECOVERING";
        ++recovery_generation_;
        stream_frame_.reset();
        last_recovery_ts_ = monotonic_ns();
        if (count_failure) {
            ++consecutive_failures_;
            last_error_ = error;
        }
    }
    frame_cv_.notify_all();
}

bool FrameServiceServer::is_recovering() const {
    std::lock_guard<std::mutex> lock(mutex_);
    return state_ == "RECOVERING";
}

void FrameServiceServer::record_serve_latency(uint64_t started_ns) {
    uint64_t elapsed_ns = monotonic_ns() - started_ns;
    double elapsed_ms = static_cast<double>(elapsed_ns) / 1000000.0;
    std::lock_guard<std::mutex> lock(mutex_);
    if (serve_latency_samples_ < 128) {
        avg_frame_serve_latency_ms_ =
            ((avg_frame_serve_latency_ms_ * serve_latency_samples_) + elapsed_ms) /
            static_cast<double>(serve_latency_samples_ + 1);
        ++serve_latency_samples_;
    } else {
        avg_frame_serve_latency_ms_ = (avg_frame_serve_latency_ms_ * 127.0 + elapsed_ms) / 128.0;
    }
}

void FrameServiceServer::record_capture_copy_latency(uint64_t started_ns) {
    uint64_t elapsed_ns = monotonic_ns() - started_ns;
    double elapsed_ms = static_cast<double>(elapsed_ns) / 1000000.0;
    std::lock_guard<std::mutex> lock(mutex_);
    if (capture_copy_latency_samples_ < 128) {
        avg_capture_copy_latency_ms_ =
            ((avg_capture_copy_latency_ms_ * capture_copy_latency_samples_) + elapsed_ms) /
            static_cast<double>(capture_copy_latency_samples_ + 1);
        ++capture_copy_latency_samples_;
    } else {
        avg_capture_copy_latency_ms_ = (avg_capture_copy_latency_ms_ * 127.0 + elapsed_ms) / 128.0;
    }
}

double FrameServiceServer::avg_frame_serve_latency_ms() const {
    std::lock_guard<std::mutex> lock(mutex_);
    return avg_frame_serve_latency_ms_;
}

bool FrameServiceServer::acquire_payload_send_slot() {
    std::unique_lock<std::mutex> lock(mutex_);
    payload_cv_.wait(lock, [&]() {
        return !running_ || active_payload_sends_ < max_payload_sends_;
    });
    if (!running_) {
        return false;
    }
    ++active_payload_sends_;
    return true;
}

void FrameServiceServer::release_payload_send_slot() {
    {
        std::lock_guard<std::mutex> lock(mutex_);
        if (active_payload_sends_ > 0) {
            --active_payload_sends_;
        }
    }
    payload_cv_.notify_one();
}

FrameServiceStatus FrameServiceServer::write_payload_message(int fd,
                                                             const std::string& header,
                                                             const std::vector<uint8_t>& payload) {
    if (payload.empty()) {
        return write_uds_message(fd, header, payload);
    }
    if (!acquire_payload_send_slot()) {
        return FrameServiceStatus::TRANSPORT_ERROR;
    }
    FrameServiceStatus status = write_uds_message(fd, header, payload);
    release_payload_send_slot();
    return status;
}

static bool requested_luma_grid(cJSON* options, const FrameMetadata& meta, LumaGrid* grid) {
    if (!meta.width || !meta.height || meta.width > 4096 || meta.height > 4096) return false;
    const uint64_t columns = json_u64(options, "columns");
    const uint64_t rows = json_u64(options, "rows");
    const uint64_t step = json_u64(options, "step");
    const uint64_t ignore = json_u64(options, "ignore_top_percent");
    if (!columns || columns > 128 || !rows || rows > 128 || !step || step > 16 || ignore >= 100)
        return false;

    // As on the Agent, never apply a cached active area to a new source size.
    uint64_t x = 0, y = 0, w = meta.width, h = meta.height;
    if (json_u64(options, "source_width") == meta.width &&
        json_u64(options, "source_height") == meta.height) {
        x = json_u64(options, "x");
        y = json_u64(options, "y");
        w = json_u64(options, "width");
        h = json_u64(options, "height");
        if (!w || !h || x >= meta.width || y >= meta.height ||
            w > meta.width - x || h > meta.height - y) return false;
    }
    const uint64_t skip = h * ignore / 100;
    grid->x = x;
    grid->y = y + skip;
    grid->width = w;
    grid->height = h - skip;
    grid->columns = std::min(columns, w);
    grid->rows = std::min(rows, h - skip);
    grid->step = step;
    return true;
}

FrameServiceStatus FrameServiceServer::write_frame_response(
    int fd, const char* method, std::shared_ptr<const FrameBufferFrame> frame,
    bool stale, cJSON* request, FrameTiming* timing) {
    const bool original_frame = strcmp(method, "get_frame") == 0;
    std::string format = original_frame ? "raw" : json_string(request, "format");
    if (format.empty()) format = "raw";
    int quality = original_frame ? 0 : static_cast<int>(json_u32(request, "quality"));
    if (quality <= 0) quality = kDefaultScreenshotJpegQuality;
    bool crop_black = !original_frame && json_bool(request, "crop_black");
    uint64_t requested_minimal_width = original_frame ? 0 : json_u64(request, "minimal_width");
    uint64_t requested_screen_width = original_frame ? 0 : json_u64(request, "screen_width");
    uint64_t requested_screen_height = original_frame ? 0 : json_u64(request, "screen_height");
    uint64_t started_ns = monotonic_ns();
    FrameMetadata metadata = frame->metadata;
    if (stale) {
        metadata.stale = true;
    }
    const auto send = [&](const std::vector<uint8_t>& payload, const std::string& extra) {
        const std::string header = std::string("{\"type\":\"response\",\"method\":\"") + method +
            "\",\"status\":\"OK\",\"frame\":" + frame_metadata_json(metadata) + extra + "}";
        if (timing) {
            timing->width = metadata.width;
            timing->height = metadata.height;
            timing->last = FrameTiming::Clock::now();
        }
        // Video subscribers have independent send deadlines and never hold
        // the screenshot payload slot.
        const auto status = strcmp(method, "video_stream") == 0
            ? write_uds_message(fd, header, payload) : write_payload_message(fd, header, payload);
        if (timing) timing->mark(timing->write_us);
        if (status == FrameServiceStatus::OK) record_serve_latency(started_ns);
        return status;
    };
    const auto send_jpeg = [&](std::vector<uint8_t>& jpeg) {
        if (strcmp(method, "latest_frame") != 0) return send(jpeg, "");
        const bool ground = json_bool(request, "grounding");
        auto* options = cJSON_GetObjectItem(request, "progress_v1");
        const bool progress = options && options->type == cJSON_Object && !metadata.stale;
        if (!ground && !progress) return send(jpeg, "");
        // The resident helper accepts one image at a time. Reserve it before
        // allocating any RGA scratch or annotation memory, never queue frames.
        static std::mutex detector_mutex;
        std::unique_lock<std::mutex> detector_lock(detector_mutex, std::defer_lock);
        const bool prepare = ground && !metadata.stale && detector_lock.try_lock();
        std::vector<uint8_t> features, canvas, resized_rgb;
        FrameNV12View view{};
        if (timing) timing->last = FrameTiming::Clock::now();
        if ((progress || prepare) && frame->image && frame->image->nv12_view(&view) &&
            crop_nv12_view(&view, metadata)) {
            if (progress) {
                const auto* x = cJSON_GetObjectItem(options, "tap_x");
                const auto* y = cJSON_GetObjectItem(options, "tap_y");
                const bool tap = x && y && x->type == cJSON_Number && y->type == cJSON_Number;
                sample_progress(view, tap ? x->valueint : -1, tap ? y->valueint : -1, &features);
                if (timing) timing->mark(timing->progress_us);
            }
            if (prepare) {
                const auto box = grounding_letterbox(metadata.width, metadata.height,
                                                     GROUNDING_MODEL_SIDE, GROUNDING_MODEL_SIDE);
                const auto start = FrameTiming::Clock::now();
                const bool ok = frame->image->resize_rgb(metadata, box.w, box.h, &resized_rgb, timing) &&
                                resized_rgb.size() == static_cast<size_t>(box.w) * box.h * 3;
                if (!ok) resized_rgb.clear();
                if (timing) {
                    timing->rga_rgb = ok;
                    timing->rga_us = std::chrono::duration_cast<std::chrono::microseconds>(
                        FrameTiming::Clock::now() - start).count();
                }
                copy_nv12_view(view, &canvas);
            }
        }
        // Return the immutable DMA slot before inference. Only the private
        // cropped canvas can be painted; the original JPEG stays untouched.
        frame.reset();
        std::string extra;
        if (ground) {
            std::string result;
            if (metadata.stale) {
                result = R"({"bytes":0,"elements":[],"error":"stale frame"})";
            } else if (!prepare) {
                result = R"({"bytes":0,"elements":[],"error":"detector busy"})";
            } else {
                result = ground_frame_jpeg(detector_, metadata.width, metadata.height, resized_rgb,
                                           quality, &jpeg, &canvas, timing);
                detector_lock.unlock();
            }
            if (timing) timing->mark(timing->grounding_us);
            extra = ",\"grounding\":" + result;
        }
        if (!features.empty()) {
            extra += ",\"progress_v1_bytes\":" + std::to_string(features.size());
            jpeg.insert(jpeg.end(), features.begin(), features.end());
        }
        return send(jpeg, extra);
    };
    const auto read_luma = [&](FrameLumaView* view) {
        if (timing) timing->last = FrameTiming::Clock::now();
        const bool ok = frame->image->luma_view(view);
        if (timing) timing->mark(timing->sync_us);
        return ok;
    };
    // An optional raw-request extension: old services and unsupported layouts
    // return the ordinary raw frame for the Agent to sample locally.
    cJSON* options = cJSON_GetObjectItem(request, "luma_grid");
    if (options && format == "raw" && !crop_black && strcmp(method, "latest_frame") == 0 &&
        (metadata.pixel_format == "nv12" || metadata.pixel_format == "nv16")) {
        LumaGrid grid{};
        if (!requested_luma_grid(options, metadata, &grid)) return FrameServiceStatus::INTERNAL_ERROR;
        std::vector<uint8_t> samples;
        FrameLumaView view{frame->data.data(), frame->data.size(), metadata.stride, 1};
        const bool sampled = (!frame->image || read_luma(&view)) &&
            sample_luma_grid(view.data, view.bytes, view.stride, grid, &samples);
        if (sampled) {
            metadata.source_width = metadata.width;
            metadata.source_height = metadata.height;
            metadata.width = grid.columns;
            metadata.height = grid.rows;
            metadata.pixel_format = "luma_grid";
            metadata.stride = grid.columns * 8;
            metadata.planes.clear();
            metadata.bytes = samples.size();
            return send(samples, "");
        }
    }
    const uint32_t minimal_width = requested_minimal_width > metadata.width
                                       ? metadata.width
                                       : static_cast<uint32_t>(requested_minimal_width);
    const uint32_t screen_width = requested_screen_width > UINT32_MAX
                                      ? 0
                                      : static_cast<uint32_t>(requested_screen_width);
    const uint32_t screen_height = requested_screen_height > UINT32_MAX
                                       ? 0
                                       : static_cast<uint32_t>(requested_screen_height);

    bool tried_dma = false;
    if (frame->image && format == "jpeg") {
        std::vector<uint8_t> jpeg;
        FrameMetadata encoded_metadata = metadata;
        bool encoded = false;
        if (!crop_black) {
            tried_dma = true;
            if (timing) timing->last = FrameTiming::Clock::now();
            encoded = frame->image->encode_jpeg(quality, &jpeg, timing);
            encoded_metadata.source_width = metadata.width;
            encoded_metadata.source_height = metadata.height;
            encoded_metadata.crop_x = encoded_metadata.crop_y = 0;
            encoded_metadata.crop_width = metadata.width;
            encoded_metadata.crop_height = metadata.height;
        } else {
            // Geometry-only crops need no CPU access. Auto crops read only
            // the current DMA image's Y plane, never a previous screen.
            FrameLumaView luma{};
            if (timing) timing->last = FrameTiming::Clock::now();
            const bool centered = minimal_width && !(screen_width && screen_height);
            const bool resolved = centered
                ? (metadata.bytes <= SIZE_MAX &&
                   resolve_frame_center_crop(metadata, static_cast<size_t>(metadata.bytes),
                                             minimal_width, metadata.height, &encoded_metadata))
                : (read_luma(&luma) &&
                   resolve_luma_crop(metadata, luma, screen_width, screen_height, &encoded_metadata));
            if (timing) timing->mark(timing->crop_us);
            if (resolved) {
                tried_dma = true;
                encoded = frame->image->encode_jpeg_crop(
                    quality, encoded_metadata.crop_x, encoded_metadata.crop_y,
                    encoded_metadata.crop_width, encoded_metadata.crop_height, &jpeg, timing);
            }
        }
        if (encoded) {
            if (timing) timing->dma_jpeg = true;
            metadata = encoded_metadata;
            metadata.stride = 0;
            metadata.planes.clear();
            metadata.pixel_format = "jpeg";
            metadata.bytes = jpeg.size();
            return send_jpeg(jpeg);
        }
    }
    std::vector<uint8_t> materialized;
    if (frame->image) {
        if (timing) timing->last = FrameTiming::Clock::now();
        if (!frame->image->copy_raw(&materialized)) return FrameServiceStatus::INTERNAL_ERROR;
        if (timing) timing->mark(timing->copy_us);
    }
    const std::vector<uint8_t>& raw_data = frame->image ? materialized : frame->data;

    std::vector<uint8_t> transformed_payload;
    const std::vector<uint8_t>* payload = &raw_data;
    FrameMetadata transformed_metadata = metadata;
    std::vector<uint8_t> cropped_raw_payload;
    enum class RequestedCropMode { kAspect, kCentered, kBlackBars };
    const RequestedCropMode crop_mode =
        screen_width > 0 && screen_height > 0
            ? RequestedCropMode::kAspect
            : minimal_width > 0 ? RequestedCropMode::kCentered
                                 : RequestedCropMode::kBlackBars;
    const auto resolve_requested_crop = [&]() -> bool {
        if (crop_mode == RequestedCropMode::kAspect) {
            return resolve_frame_center_aspect_auto_crop(
                metadata, raw_data, screen_width, screen_height,
                &transformed_metadata);
        }
        if (crop_mode == RequestedCropMode::kCentered) {
            return resolve_frame_center_crop(metadata, raw_data, minimal_width,
                                             metadata.height, &transformed_metadata);
        }
        return resolve_frame_black_bars_crop(metadata, raw_data,
                                             &transformed_metadata);
    };
    const auto materialize_requested_crop = [&]() -> bool {
        if (crop_mode == RequestedCropMode::kAspect) {
            return crop_frame_center_aspect_auto(
                metadata, raw_data, screen_width, screen_height,
                &transformed_metadata, &cropped_raw_payload);
        }
        if (crop_mode == RequestedCropMode::kCentered) {
            return crop_frame_horizontal_center(metadata, raw_data, minimal_width,
                                                &transformed_metadata,
                                                &cropped_raw_payload);
        }
        return crop_frame_black_bars(metadata, raw_data,
                                     &transformed_metadata,
                                     &cropped_raw_payload);
    };

    if (timing) timing->last = FrameTiming::Clock::now();
    if (crop_black && format == "jpeg") {
        if (!resolve_requested_crop()) {
            crop_black = false;
            transformed_metadata = metadata;
        }
    } else if (crop_black && format == "raw") {
        if (!materialize_requested_crop()) {
            crop_black = false;
            transformed_metadata = metadata;
        } else {
            payload = &cropped_raw_payload;
        }
    }
    if (timing && crop_black) timing->mark(timing->crop_us);
    if (format == "jpeg") {
        const uint32_t source_width = metadata.width;
        const uint32_t source_height = metadata.height;
        uint32_t encoded_width = 0, encoded_height = 0;
        uint32_t crop_x = 0, crop_y = 0;
        const uint32_t venc_crop_x = crop_black ? transformed_metadata.crop_x : 0;
        const uint32_t venc_crop_y = crop_black ? transformed_metadata.crop_y : 0;
        const uint32_t venc_crop_width = crop_black
                                             ? transformed_metadata.crop_width
                                             : metadata.width;
        const uint32_t venc_crop_height = crop_black
                                              ? transformed_metadata.crop_height
                                              : metadata.height;
        const bool venc_encoded =
            (!tried_dma && frame->image && frame->image->encode_jpeg_crop(
                quality, venc_crop_x, venc_crop_y, venc_crop_width, venc_crop_height,
                &transformed_payload, timing)) ||
            ((metadata.pixel_format == "uyvy" || metadata.pixel_format == "yuyv") &&
            encode_yuv_to_jpeg_hw_with_crop(
                raw_data, metadata.width, metadata.height,
                metadata.pixel_format, quality,
                venc_crop_x, venc_crop_y, venc_crop_width, venc_crop_height,
                &transformed_payload));
        if (venc_encoded) {
            if (timing) timing->dma_jpeg = static_cast<bool>(frame->image);
            encoded_width = venc_crop_width;
            encoded_height = venc_crop_height;
            crop_x = venc_crop_x;
            crop_y = venc_crop_y;
        } else {
            if (crop_black) {
                if (!materialize_requested_crop()) {
                    crop_black = false;
                    transformed_metadata = metadata;
                    payload = &raw_data;
                } else {
                    payload = &cropped_raw_payload;
                }
            }
            uint32_t encoder_crop_x = 0, encoder_crop_y = 0;
            if (!encode_yuv_to_jpeg_hw(*payload, transformed_metadata, quality,
                                       &transformed_payload,
                                       &encoded_width, &encoded_height,
                                       &encoder_crop_x, &encoder_crop_y,
                                       0, false)) {
                return FrameServiceStatus::INTERNAL_ERROR;
            }
            crop_x = encoder_crop_x;
            crop_y = encoder_crop_y;
        }
        payload = &transformed_payload;
        metadata.source_width = source_width;
        metadata.source_height = source_height;
        metadata.crop_x = crop_x;
        metadata.crop_y = crop_y;
        metadata.crop_width = encoded_width;
        metadata.crop_height = encoded_height;
        metadata.width = encoded_width;
        metadata.height = encoded_height;
        metadata.stride = 0;
        metadata.planes.clear();
        metadata.pixel_format = "jpeg";
        metadata.bytes = payload->size();
        return send_jpeg(transformed_payload);
    } else if (format == "raw" && crop_black) {
        metadata = transformed_metadata;
    }

    return send(*payload, "");
}

// Subscription options are bounded before allocating capture work or waiting.
static bool stream_option(cJSON* request, const char* name, uint32_t fallback,
                          uint32_t maximum, uint32_t* out) {
    cJSON* item = cJSON_GetObjectItem(request, name);
    if (!item) {
        *out = fallback;
        return true;
    }
    if (item->type != cJSON_Number || !(item->valuedouble >= 1) ||
        !(item->valuedouble <= maximum)) return false;
    *out = static_cast<uint32_t>(item->valuedouble);
    return item->valuedouble == *out;
}

// Video clients and User Agent sessions share one capture worker. A session
// holds the stream open without continuously encoding or transmitting video.
bool FrameServiceServer::begin_stream(uint32_t& count, uint64_t* recovery_generation) {
    std::lock_guard<std::mutex> lock(mutex_);
    if (!running_ || count >= 8 || (!active_stream_handler_ && !stream_handler_)) return false;
    ++count;
    if (recovery_generation) *recovery_generation = recovery_generation_;
    if (!active_stream_handler_) {
        ++stream_generation_;
        stream_frame_.reset();
        active_stream_handler_ = stream_handler_;
        active_stream_handler_(true);
    }
    return true;
}

void FrameServiceServer::end_stream(uint32_t& count) {
    {
        std::lock_guard<std::mutex> lock(mutex_);
        --count;
        if (active_capture_sessions_ == 0 && active_video_streams_ == 0) {
            active_stream_handler_(false);
            active_stream_handler_ = {};
            stream_frame_.reset();
        }
    }
    frame_cv_.notify_all();
}

bool FrameServiceServer::has_capture_sessions() const {
    std::lock_guard<std::mutex> lock(mutex_);
    return active_capture_sessions_ != 0;
}

void FrameServiceServer::serve_capture_session(int fd) {
    if (!begin_stream(active_capture_sessions_)) {
        write_uds_message(fd, status_response("capture_session", FrameServiceStatus::SERVICE_RECOVERING), {});
        return;
    }
    AICO_LOG_INFO("server", "capture_session_started", "fd=%d", fd);
    // Connection lifetime is the lease, including when the Agent crashes.
    // Acknowledge admission, not HDMI readiness: capture can recover in place.
    if (write_uds_message(fd, R"({"type":"response","method":"capture_session","status":"OK"})",
                          {}) == FrameServiceStatus::OK) {
        struct pollfd peer = {fd, POLLIN, 0};
        while (true) {
            const int result = ::poll(&peer, 1, 100);
            if (result > 0 || (result < 0 && errno != EINTR)) break;
            std::lock_guard<std::mutex> lock(mutex_);
            if (!running_) break;
        }
    }
    end_stream(active_capture_sessions_);
    AICO_LOG_INFO("server", "capture_session_ended", "fd=%d", fd);
}

void FrameServiceServer::serve_video_stream(cJSON* request, int fd) {
    uint32_t fps = 15, timeout_ms = kDefaultFrameWaitMs, quality = 80, bitrate = 4000000;
    std::string format = json_string(request, "format");
    if (!cJSON_GetObjectItem(request, "format")) {
        format = "jpeg";
        cJSON_AddStringToObject(request, "format", "jpeg");
    }
    const bool encoded_video = format == "h264" || format == "h265";
    if ((format != "raw" && format != "jpeg" && !encoded_video) ||
        !stream_option(request, "fps", 15, 60, &fps) ||
        !stream_option(request, "timeout_ms", kDefaultFrameWaitMs, 60000, &timeout_ms) ||
        !stream_option(request, "quality", 80, 100, &quality) ||
        !stream_option(request, "bitrate", 4000000, 20000000, &bitrate) ||
        (encoded_video && (fps > 30 || bitrate < 128000 || json_bool(request, "crop_black")))) {
        write_uds_message(fd, status_response("video_stream", FrameServiceStatus::INTERNAL_ERROR), {});
        return;
    }
    if (!cJSON_GetObjectItem(request, "quality")) cJSON_AddNumberToObject(request, "quality", quality);
    uint64_t recovery_generation;
    if (!begin_stream(active_video_streams_, &recovery_generation)) {
        write_uds_message(fd, status_response("video_stream", FrameServiceStatus::SERVICE_RECOVERING), {});
        return;
    }

    // Per-subscriber backpressure cannot hold the screenshot send semaphore.
    struct timeval send_timeout;
    send_timeout.tv_sec = 1;
    send_timeout.tv_usec = 0;
    ::setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &send_timeout, sizeof(send_timeout));
    uint64_t since_seq = json_u64(request, "since_seq");
    typedef std::chrono::steady_clock Clock;
    const std::chrono::microseconds interval((1000000 + fps - 1) / fps);
    Clock::time_point next_frame = Clock::now();
    Clock::time_point deadline = Clock::now() + std::chrono::milliseconds(timeout_ms);
    FrameServiceStatus status = FrameServiceStatus::OK;
    FrameVideoEncoder encoder;
    VideoActiveAreaSampler active_area;
    while (true) {
        struct pollfd peer = {fd, POLLIN, 0};
        if (::poll(&peer, 1, 0) > 0) break;  // close or unexpected input
        std::shared_ptr<const FrameBufferFrame> frame;
        {
            std::unique_lock<std::mutex> lock(mutex_);
            if (!running_ || state_ == "RECOVERING" || recovery_generation != recovery_generation_) {
                status = FrameServiceStatus::SERVICE_RECOVERING;
                break;
            }
            const Clock::time_point now = Clock::now();
            if (now >= next_frame && stream_frame_ && stream_frame_->metadata.seq > since_seq) {
                frame = stream_frame_;
                if (since_seq <= invalidated_through_seq_) active_area = VideoActiveAreaSampler{};
            } else if (now >= deadline) {
                status = FrameServiceStatus::TIMEOUT;
                break;
            } else {
                Clock::time_point wake = std::min(deadline, now + std::chrono::milliseconds(100));
                if (next_frame > now) wake = std::min(wake, next_frame);
                frame_cv_.wait_until(lock, wake);
                continue;
            }
        }
        // Count encoding and socket writes toward the frame period. Starting
        // the timer after sending adds that work to every requested interval.
        // Anchor to this frame's start so a delayed client never catches up
        // with a burst of frames.
        next_frame = Clock::now() + interval;
        if (encoded_video) {
            if (!frame->image) {
                // A temporarily exhausted DMA pool must not end a subscription.
                // Advance past this CPU-only frame without extending its timeout.
                since_seq = frame->metadata.seq;
                continue;
            }
            // Sample before encoding so variable VENC latency cannot shorten
            // the interval between luma reads.
            FrameMetadata metadata = frame->metadata;
            active_area.apply(*frame->image, metadata, Clock::now());
            std::vector<uint8_t> encoded;
            if (!encoder.encode(frame->image, frame->metadata, format, fps, bitrate, &encoded)) {
                status = FrameServiceStatus::INTERNAL_ERROR;
            } else {
                metadata.pixel_format = format;
                metadata.stride = 0;
                metadata.planes.clear();
                metadata.source_width = metadata.crop_width = metadata.width;
                metadata.source_height = metadata.crop_height = metadata.height;
                metadata.crop_x = metadata.crop_y = 0;
                metadata.bytes = encoded.size();
                const std::string header = "{\"type\":\"response\",\"method\":\"video_stream\",\"status\":\"OK\",\"frame\":" +
                    frame_metadata_json(metadata) + "}";
                status = write_uds_message(fd, header, encoded);
            }
        } else {
            status = write_frame_response(fd, "video_stream", frame, false, request);
        }
        if (status != FrameServiceStatus::OK) break;
        since_seq = frame->metadata.seq;
        // A low requested FPS is intentional, not a frame timeout.
        deadline = std::max(next_frame, Clock::now()) + std::chrono::milliseconds(timeout_ms);
    }
    end_stream(active_video_streams_);
    if (status != FrameServiceStatus::OK && status != FrameServiceStatus::TRANSPORT_ERROR) {
        write_uds_message(fd, status_response("video_stream", status), {});
    }
}

// The detector runs in its own resident process. Paint its display list on
// the *supplied* JPEG, never a new capture or a shared video buffer.
static bool render_grounding(cJSON* root, const std::vector<uint8_t>& payload,
                             std::vector<uint8_t>* output) {
    const uint64_t width = json_u64(root, "width"), height = json_u64(root, "height");
    const uint64_t count = json_u64(root, "rect_count");
    if (!width || !height || width > 2048 || height > 2048 || !count || count > 2048)
        return false;
    const size_t offset = count * 11; // four LE uint16 coordinates + RGB
    if (payload.size() <= offset || payload.size() - offset > GROUNDING_MAX_JPEG) return false;
    // Limit temporary image memory even when several clients request marks.
    // Busy clients can use their local renderer instead of blocking capture.
    static std::mutex render_mutex;
    std::unique_lock<std::mutex> lock(render_mutex, std::try_to_lock);
    if (!lock) return false;
    std::unique_ptr<uint8_t, decltype(&free)> rgb(
        decode_grounding_jpeg(payload.data() + offset, payload.size() - offset, width, height), free);
    if (!rgb) return false;
    size_t remaining = 4 * 1920 * 1080;
    for (size_t pos = 0; pos < offset; pos += 11) {
        const uint8_t* op = payload.data() + pos;
        const auto coord = [op](size_t i) -> size_t { return op[i] | (op[i + 1] << 8); };
        const size_t left = coord(0), top = coord(2), right = coord(4), bottom = coord(6);
        if (left >= right || top >= bottom || right > width || bottom > height) return false;
        const size_t pixels = (right - left) * (bottom - top);
        if (pixels > remaining) return false;
        remaining -= pixels;
        for (size_t y = top; y < bottom; ++y) {
            uint8_t* row = rgb.get() + (y * width + left) * 3;
            for (size_t x = left; x < right; ++x, row += 3) memcpy(row, op + 8, 3);
        }
    }
    return encode_frame_to_jpeg_hw(rgb.get(), width, height, kDefaultScreenshotJpegQuality,
                                    output, nullptr, nullptr, nullptr, nullptr, 0, false);
}

void FrameServiceServer::handle_request(const UdsMessage& request, int fd) {
    cJSON* root = cJSON_Parse(request.header_json.c_str());
    if (!root) {
        write_uds_message(fd, status_response("unknown", FrameServiceStatus::TRANSPORT_ERROR), std::vector<uint8_t>());
        return;
    }

    std::string method = json_string(root, "method");
    if (method == "render_grounding") {
        const uint64_t start = monotonic_ns();
        std::vector<uint8_t> jpeg;
        if (render_grounding(root, request.payload, &jpeg)) {
            write_uds_message(fd, R"({"type":"response","method":"render_grounding","status":"OK"})", jpeg);
            AICO_LOG_INFO("server", "grounding_rendered", "elapsed_us=%llu bytes=%zu",
                          static_cast<unsigned long long>((monotonic_ns() - start) / 1000), jpeg.size());
        } else {
            write_uds_message(fd, status_response("render_grounding", FrameServiceStatus::INTERNAL_ERROR), {});
        }
    } else if (method == "health") {
        std::string state;
        uint32_t consecutive_failures = 0;
        std::string last_error;
        uint64_t last_recovery_ts = 0;
        uint64_t latest_seq = 0;
        uint64_t capture_ts_ns = 0;
        bool on_demand = false;
        uint32_t active_video_streams = 0;
        uint32_t active_capture_sessions = 0;
        double avg_capture_copy_latency_ms = 0.0;
        {
            std::lock_guard<std::mutex> lock(mutex_);
            state = state_;
            active_video_streams = active_video_streams_;
            active_capture_sessions = active_capture_sessions_;
            consecutive_failures = consecutive_failures_;
            last_error = last_error_;
            last_recovery_ts = last_recovery_ts_;
            on_demand = static_cast<bool>(capture_handler_);
            if (on_demand) {
                latest_seq = on_demand_latest_seq_;
                capture_ts_ns = on_demand_capture_ts_ns_;
            } else {
                std::shared_ptr<const FrameBufferFrame> frame;
                if (ring_.latest_frame_ref(0, &frame) == FrameServiceStatus::OK) {
                    latest_seq = frame->metadata.seq;
                    capture_ts_ns = frame->metadata.capture_ts_ns;
                }
            }
            avg_capture_copy_latency_ms = avg_capture_copy_latency_ms_;
        }
        // A responsive socket does not imply the capture worker can deliver
        // frames. Do not overwrite recovery history for a transient stall.
        if (capture_watchdog_.status() != FrameCaptureWatchdog::Status::Healthy) {
            state = "STALLED";
            last_error = "capture worker stalled";
        }
        const uint64_t now = monotonic_ns();
        const uint64_t frame_age_ms = capture_ts_ns != 0 && now > capture_ts_ns
            ? (now - capture_ts_ns) / 1000000ULL : 0;
        std::string header = "{\"type\":\"response\",\"method\":\"health\",\"status\":\"OK\"";
        header += ",\"state\":\"" + escape_json(state) + "\"";
        header += ",\"capture_mode\":\"" + std::string(on_demand ? "on_demand" : "buffered") + "\"";
        header += ",\"active_video_streams\":" + std::to_string(active_video_streams);
        header += ",\"active_capture_sessions\":" + std::to_string(active_capture_sessions);
        header += ",\"latest_seq\":" + std::to_string(latest_seq);
        header += ",\"frame_age_ms\":" + std::to_string(frame_age_ms);
        header += ",\"ring_buffer_size\":" + std::to_string(on_demand ? 0 : ring_.capacity());
        header += ",\"ring_buffer_used\":" + std::to_string(on_demand ? 0 : ring_.size());
        header += ",\"consecutive_failures\":" + std::to_string(consecutive_failures);
        header += ",\"last_error\":\"" + escape_json(last_error) + "\"";
        header += ",\"last_recovery_ts\":" + u64_json(last_recovery_ts);
        header += ",\"avg_frame_serve_latency_ms\":" + std::to_string(avg_frame_serve_latency_ms());
        header += ",\"avg_capture_copy_latency_ms\":" + std::to_string(avg_capture_copy_latency_ms);
        header += "}";
        write_uds_message(fd, header, std::vector<uint8_t>());
    } else if (method == "video_stream" || method == "capture_session") {
        if (method == "capture_session") serve_capture_session(fd);
        else serve_video_stream(root, fd);
        // A subscription owns this connection until it ends. Do not allow a
        // partially written stream message to be followed by another request.
        ::shutdown(fd, SHUT_RDWR);
    } else if (method == "latest_frame") {
        const uint64_t request_started_ns = monotonic_ns();
        const PeerIdentity peer = peer_identity(fd);
        uint64_t since_seq = json_u64(root, "since_seq");
        uint32_t timeout_ms = json_u32(root, "timeout_ms");
        std::string format = json_string(root, "format");
        if (format.empty()) {
            format = "raw";
        }
        if (format == "raw" && cJSON_GetObjectItem(root, "luma_grid")) format = "luma_grid";
        const auto* grounding = cJSON_GetObjectItem(root, "grounding");
        if (grounding && grounding->type != cJSON_False &&
            (grounding->type != cJSON_True || format != "jpeg")) {
            cJSON_Delete(root);
            write_uds_message(fd, status_response("latest_frame", FrameServiceStatus::INTERNAL_ERROR), {});
            return;
        }

        std::shared_ptr<const FrameBufferFrame> frame;
        bool recovering = false;
        CaptureHandler capture_handler;
        uint64_t request_id = 0;
        std::string request_state;
        {
            std::lock_guard<std::mutex> lock(mutex_);
            capture_handler = capture_handler_;
            request_id = ++capture_request_count_;
            request_state = state_;
        }
        AICO_LOG_INFO("server", "capture_request_received",
                       "request_id=%llu peer_pid=%ld peer_uid=%ld peer_gid=%ld peer_name=%s state=%s capture_mode=%s timeout_ms=%u format=%s",
                       static_cast<unsigned long long>(request_id),
                       peer.pid, peer.uid, peer.gid, peer.process_name.c_str(),
                       request_state.c_str(),
                       capture_handler ? "on_demand" : "buffered",
                       timeout_ms, format.c_str());
        const bool fresh = json_bool(root, "fresh");
        FrameServiceStatus status = FrameServiceStatus::NO_NEW_FRAME;
        bool streaming = false;
        bool waited_for_stream = false;
        typedef std::chrono::steady_clock CaptureClock;
        const CaptureClock::time_point capture_deadline = CaptureClock::now() +
            std::chrono::milliseconds(timeout_ms > 0 ? timeout_ms : kDefaultFrameWaitMs);
        {
            std::unique_lock<std::mutex> lock(mutex_);
            streaming = static_cast<bool>(active_stream_handler_);
            if (streaming) {
                waited_for_stream = true;
                // A frame already queued by V4L2 can be published after a tap
                // even though it was captured before the screenshot request.
                if (fresh) since_seq = std::max(since_seq, on_demand_latest_seq_);
                const auto frame_ready = [&]() {
                    return stream_frame_ && stream_frame_->metadata.seq > since_seq &&
                           (!fresh || !stream_frame_->metadata.capture_ts_ns ||
                            stream_frame_->metadata.capture_ts_ns >= request_started_ns);
                };
                // Only a capture session guarantees that recovery will keep
                // running. A video-only recovery terminates its subscribers.
                const auto unavailable = [&]() {
                    return state_ == "RECOVERING" && (!fresh || !active_capture_sessions_);
                };
                frame_cv_.wait_until(lock, capture_deadline, [&]() {
                    return !running_ || unavailable() || !active_stream_handler_ || frame_ready();
                });
                streaming = static_cast<bool>(active_stream_handler_);
                if (state_ == "RECOVERING" || !running_) {
                    status = FrameServiceStatus::SERVICE_RECOVERING;
                    streaming = true;
                } else if (streaming) {
                    if (frame_ready()) frame = stream_frame_;
                    status = frame ? FrameServiceStatus::OK : FrameServiceStatus::TIMEOUT;
                }
            }
        }
        uint32_t remaining_timeout_ms = timeout_ms;
        if (waited_for_stream && !streaming) {
            const CaptureClock::time_point now = CaptureClock::now();
            if (now >= capture_deadline) {
                streaming = true; // Return TIMEOUT without starting a second wait.
                status = FrameServiceStatus::TIMEOUT;
            } else {
                remaining_timeout_ms = static_cast<uint32_t>(std::max<int64_t>(1,
                    std::chrono::duration_cast<std::chrono::milliseconds>(capture_deadline - now).count()));
            }
        }
        if (streaming) {
            // The stream worker owns capture; screenshots only retain a frame
            // reference while cropping, encoding, or writing their response.
        } else if (capture_handler) {
            FrameMetadata metadata;
            std::vector<uint8_t> data;
            const uint64_t capture_started_ns = monotonic_ns();
            status = capture_handler(remaining_timeout_ms, &metadata, &data);
            if (status == FrameServiceStatus::OK) {
                record_capture_copy_latency(capture_started_ns);
                std::shared_ptr<FrameBufferFrame> captured(new FrameBufferFrame());
                captured->metadata = metadata;
                captured->metadata.bytes = data.size();
                {
                    std::lock_guard<std::mutex> lock(mutex_);
                    captured->metadata.seq = ++on_demand_latest_seq_;
                    on_demand_capture_ts_ns_ = captured->metadata.capture_ts_ns;
                    consecutive_failures_ = 0;
                }
                captured->data.swap(data);
                frame = captured;
            }
        } else {
            recovering = is_recovering();
            status = recovering ? ring_.latest_frame_ref(0, &frame)
                                : ring_.latest_frame_ref(since_seq, &frame);
            if (recovering && status == FrameServiceStatus::NO_NEW_FRAME) {
                status = FrameServiceStatus::SERVICE_RECOVERING;
            }
            if (status == FrameServiceStatus::NO_NEW_FRAME && remaining_timeout_ms > 0) {
                std::unique_lock<std::mutex> lock(mutex_);
                frame_cv_.wait_for(lock, std::chrono::milliseconds(remaining_timeout_ms), [&]() {
                    return !running_ || state_ == "RECOVERING" || ring_.latest_seq() > since_seq;
                });
                recovering = state_ == "RECOVERING";
                status = recovering ? ring_.latest_frame_ref(0, &frame)
                                    : ring_.latest_frame_ref(since_seq, &frame);
                if (status == FrameServiceStatus::NO_NEW_FRAME) {
                    status = FrameServiceStatus::TIMEOUT;
                }
            }
        }
        const uint64_t capture_us = (monotonic_ns() - request_started_ns) / 1000ULL;
        const uint64_t request_capture_elapsed_ms = capture_us / 1000ULL;
        if (status == FrameServiceStatus::OK) {
            AICO_LOG_INFO("server", "capture_request_resolved",
                           "request_id=%llu status=%s capture_elapsed_ms=%llu bytes=%zu",
                           static_cast<unsigned long long>(request_id),
                           frame_service_status_to_string(status),
                           static_cast<unsigned long long>(request_capture_elapsed_ms),
                           frame ? static_cast<size_t>(frame->metadata.bytes) : 0U);
        } else {
            AICO_LOG_WARN("server", "capture_request_resolved",
                           "request_id=%llu status=%s capture_elapsed_ms=%llu bytes=0",
                           static_cast<unsigned long long>(request_id),
                           frame_service_status_to_string(status),
                           static_cast<unsigned long long>(request_capture_elapsed_ms));
        }
        if (status == FrameServiceStatus::OK) {
            FrameTiming timing;
            const bool dma = static_cast<bool>(frame->image);
            status = write_frame_response(fd, "latest_frame", std::move(frame), recovering, root, &timing);
            const auto total_us = static_cast<unsigned long long>((monotonic_ns() - request_started_ns) / 1000ULL);
            AICO_LOG_INFO("server", "capture_response_completed",
                           "request_id=%llu status=%s streaming=%d dma=%d total_ms=%llu format=%s "
                           "width=%u height=%u dma_jpeg=%d frame_wait_us=%llu dma_sync_us=%u raw_copy_us=%u "
                           "crop_us=%u encoder_lock_us=%u encoder_config_us=%u encoder_send_us=%u "
                           "encoder_wait_us=%u jpeg_copy_us=%u grounding_us=%u progress_us=%u "
                           "rga_rgb=%d rga_us=%u rga_reused=%d detector_us=%u inference_us=%u render_us=%u "
                           "socket_write_us=%u total_us=%llu",
                           static_cast<unsigned long long>(request_id),
                           frame_service_status_to_string(status), streaming ? 1 : 0, dma ? 1 : 0,
                           total_us / 1000ULL, format.c_str(), timing.width, timing.height, timing.dma_jpeg ? 1 : 0,
                           static_cast<unsigned long long>(capture_us), timing.sync_us, timing.copy_us,
                           timing.crop_us, timing.lock_us, timing.config_us, timing.send_us, timing.wait_us,
                           timing.jpeg_copy_us, timing.grounding_us, timing.progress_us,
                           timing.rga_rgb ? 1 : 0, timing.rga_us, timing.rga_reused ? 1 : 0, timing.detector_us,
                           timing.inference_us, timing.render_us, timing.write_us, total_us);
            if (status != FrameServiceStatus::OK && status != FrameServiceStatus::TRANSPORT_ERROR) {
                write_uds_message(fd, status_response("latest_frame", status), std::vector<uint8_t>());
            }
        } else {
            write_uds_message(fd, status_response("latest_frame", status), std::vector<uint8_t>());
        }
    } else if (method == "get_frame") {
        uint64_t seq = json_u64(root, "seq");
        std::shared_ptr<const FrameBufferFrame> frame;
        bool on_demand = false;
        {
            std::lock_guard<std::mutex> lock(mutex_);
            on_demand = static_cast<bool>(capture_handler_);
        }
        FrameServiceStatus status;
        if (on_demand) {
            std::lock_guard<std::mutex> lock(mutex_);
            frame = stream_frame_;
            status = frame && frame->metadata.seq == seq
                ? FrameServiceStatus::OK : FrameServiceStatus::FRAME_NOT_FOUND;
        } else {
            status = ring_.get_frame_ref(seq, &frame);
        }
        if (status == FrameServiceStatus::OK) {
            // get_frame always returns the original compact raw image.
            status = write_frame_response(fd, "get_frame", frame, false, root);
            if (status != FrameServiceStatus::OK && status != FrameServiceStatus::TRANSPORT_ERROR) {
                write_uds_message(fd, status_response("get_frame", status), {});
            }
        } else {
            write_uds_message(fd, status_response("get_frame", status), std::vector<uint8_t>());
        }
    } else if (method == "list_frames") {
        uint32_t count = json_u32(root, "count");
        bool on_demand = false;
        {
            std::lock_guard<std::mutex> lock(mutex_);
            on_demand = static_cast<bool>(capture_handler_);
        }
        std::vector<FrameMetadata> frames;
        if (on_demand) {
            std::lock_guard<std::mutex> lock(mutex_);
            if (stream_frame_) frames.push_back(stream_frame_->metadata);
        } else {
            frames = ring_.list_frames(count);
        }
        std::string header = "{\"type\":\"response\",\"method\":\"list_frames\",\"status\":\"OK\",\"frames\":[";
        for (size_t i = 0; i < frames.size(); ++i) {
            if (i > 0) header += ",";
            header += frame_metadata_json(frames[i]);
        }
        header += "]}";
        write_uds_message(fd, header, std::vector<uint8_t>());
    } else if (method == "restart") {
        const PeerIdentity peer = peer_identity(fd);
        AICO_LOG_WARN("server", "restart_requested",
                       "peer_pid=%ld peer_uid=%ld peer_gid=%ld peer_name=%s",
                       peer.pid, peer.uid, peer.gid, peer.process_name.c_str());
        std::function<void()> handler;
        {
            std::lock_guard<std::mutex> lock(mutex_);
            handler = restart_handler_;
        }
        if (handler) {
            handler();
        }
        write_uds_message(fd, "{\"type\":\"response\",\"method\":\"restart\",\"status\":\"OK\"}", std::vector<uint8_t>());
    } else {
        write_uds_message(fd, status_response(method.empty() ? "unknown" : method.c_str(), FrameServiceStatus::INTERNAL_ERROR), std::vector<uint8_t>());
    }

    cJSON_Delete(root);
}

}  // namespace aico
