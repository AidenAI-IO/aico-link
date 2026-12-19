#include "frame_processing.h"
#include "frame_service_client.h"
#include <algorithm>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <signal.h>
#include <chrono>
#include <string.h>
#include <unistd.h>

namespace {

volatile sig_atomic_t stop_stream = 0;
void stop_stream_handler(int) { stop_stream = 1; }

enum class StreamWriteStatus { COMPLETE, STOPPED, ERROR };

StreamWriteStatus write_video_frame(int fd, const std::vector<uint8_t>& bytes,
                                   std::chrono::steady_clock::time_point deadline) {
    size_t offset = 0;
    while (offset < bytes.size()) {
        const auto remaining = std::chrono::duration_cast<std::chrono::milliseconds>(
            deadline - std::chrono::steady_clock::now()).count();
        if (stop_stream || remaining <= 0) return StreamWriteStatus::STOPPED;
        struct pollfd output = {fd, POLLOUT, 0};
        const int ready = ::poll(&output, 1, static_cast<int>(std::min<int64_t>(remaining, 100)));
        if (ready < 0) {
            if (errno == EINTR) continue;
            return StreamWriteStatus::ERROR;
        }
        if (ready == 0) continue;
        if (!(output.revents & POLLOUT)) return StreamWriteStatus::ERROR;
        const ssize_t written = ::write(fd, bytes.data() + offset, bytes.size() - offset);
        if (written < 0 && (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK)) continue;
        if (written <= 0) return StreamWriteStatus::ERROR;
        offset += static_cast<size_t>(written);
    }
    return StreamWriteStatus::COMPLETE;
}

bool parse_number(const char* text, uint32_t maximum, uint32_t* out) {
    char* end = nullptr;
    unsigned long value = strtoul(text, &end, 10);
    if (!text[0] || !end || *end || value < 1 || value > maximum) return false;
    *out = static_cast<uint32_t>(value);
    return true;
}

void usage(const char* program) {
    fprintf(stderr,
            "Usage: %s [--socket PATH] <health|latest-frame|screenshot|video-stream|list-frames|restart> [--out PATH]\n"
            "       video-stream [--fps 1..60] [--quality 1..100] [--seconds N] (MJPEG to --out or stdout)\n",
            program);
}

bool write_file(const char* path, const std::vector<uint8_t>& bytes) {
    FILE* fp = fopen(path, "wb");
    if (!fp) return false;
    size_t written = fwrite(bytes.data(), 1, bytes.size(), fp);
    fclose(fp);
    return written == bytes.size();
}

}

int main(int argc, char** argv) {
    const char* socket_path = "/tmp/frame_service.sock";
    const char* command = nullptr;
    const char* out_path = nullptr;
    aico::VideoStreamOptions stream_options;
    uint32_t seconds = 0;
    bool stream_flags = false;

    for (int i = 1; i < argc; ++i) {
        if (strcmp(argv[i], "--socket") == 0 && i + 1 < argc) {
            socket_path = argv[++i];
        } else if (strcmp(argv[i], "--out") == 0 && i + 1 < argc) {
            out_path = argv[++i];
        } else if ((strcmp(argv[i], "--fps") == 0 || strcmp(argv[i], "--quality") == 0 ||
                    strcmp(argv[i], "--seconds") == 0) && i + 1 < argc) {
            const char* flag = argv[i++];
            uint32_t* value = strcmp(flag, "--fps") == 0 ? &stream_options.fps
                : strcmp(flag, "--quality") == 0 ? &stream_options.quality : &seconds;
            uint32_t maximum = strcmp(flag, "--fps") == 0 ? 60
                : strcmp(flag, "--quality") == 0 ? 100 : 86400;
            if (!parse_number(argv[i], maximum, value)) {
                usage(argv[0]);
                return 2;
            }
            stream_flags = true;
        } else if (!command) {
            command = argv[i];
        } else {
            usage(argv[0]);
            return 2;
        }
    }

    if (!command || (stream_flags && strcmp(command, "video-stream") != 0)) {
        usage(argv[0]);
        return 2;
    }

    aico::FrameServiceClient client(socket_path);
    if (strcmp(command, "health") == 0) {
        aico::HealthResult health;
        aico::FrameServiceStatus status = client.health(&health);
        if (status != aico::FrameServiceStatus::OK) {
            fprintf(stderr, "health failed: %s\n", aico::frame_service_status_to_string(status));
            return 1;
        }
        printf("state=%s capture_mode=%s active_video_streams=%u active_capture_sessions=%u latest_seq=%llu frame_age_ms=%llu ring=%u/%u consecutive_failures=%u last_error=%s last_recovery_ts=%llu avg_frame_serve_latency_ms=%.3f avg_capture_copy_latency_ms=%.3f\n",
               health.state.c_str(),
               health.capture_mode.empty() ? "-" : health.capture_mode.c_str(),
               health.active_video_streams,
               health.active_capture_sessions,
               static_cast<unsigned long long>(health.latest_seq),
               static_cast<unsigned long long>(health.frame_age_ms),
               health.ring_buffer_used,
               health.ring_buffer_size,
               health.consecutive_failures,
               health.last_error.empty() ? "-" : health.last_error.c_str(),
               static_cast<unsigned long long>(health.last_recovery_ts),
               health.avg_frame_serve_latency_ms,
               health.avg_capture_copy_latency_ms);
        return 0;
    }

    if (strcmp(command, "video-stream") == 0) {
        aico::FrameVideoStream stream;
        aico::FrameServiceStatus status = stream.open(socket_path, stream_options);
        if (status != aico::FrameServiceStatus::OK) {
            fprintf(stderr, "video-stream failed: %s\n", aico::frame_service_status_to_string(status));
            return 1;
        }
        FILE* output = out_path ? fopen(out_path, "wb") : stdout;
        if (!output) {
            fprintf(stderr, "failed to open %s\n", out_path);
            return 1;
        }
        signal(SIGINT, stop_stream_handler);
        signal(SIGTERM, stop_stream_handler);
        signal(SIGPIPE, SIG_IGN);
        const int output_fd = fileno(output);
        const int output_flags = ::fcntl(output_fd, F_GETFL);
        if (output_flags < 0 || ::fcntl(output_fd, F_SETFL, output_flags | O_NONBLOCK) < 0) {
            status = aico::FrameServiceStatus::TRANSPORT_ERROR;
        }
        const auto started = std::chrono::steady_clock::now();
        const auto deadline = seconds > 0 ? started + std::chrono::seconds(seconds)
                                          : std::chrono::steady_clock::time_point::max();
        while (!stop_stream && status == aico::FrameServiceStatus::OK) {
            if (std::chrono::steady_clock::now() >= deadline) break;
            aico::FrameResult frame;
            status = stream.read_frame(&frame, [&]() {
                return !stop_stream && std::chrono::steady_clock::now() < deadline;
            });
            if (stop_stream || std::chrono::steady_clock::now() >= deadline) {
                status = aico::FrameServiceStatus::OK;
                break;
            }
            if (status != aico::FrameServiceStatus::OK) break;
            const auto written = write_video_frame(output_fd, frame.data, deadline);
            if (written == StreamWriteStatus::STOPPED) break;
            if (written == StreamWriteStatus::ERROR) {
                status = aico::FrameServiceStatus::TRANSPORT_ERROR;
                break;
            }
        }
        stream.close();
        if (!out_path && output_flags >= 0 && ::fcntl(output_fd, F_SETFL, output_flags) < 0)
            status = aico::FrameServiceStatus::TRANSPORT_ERROR;
        if ((out_path ? fclose(output) : fflush(output)) != 0) status = aico::FrameServiceStatus::TRANSPORT_ERROR;
        if (status != aico::FrameServiceStatus::OK) {
            fprintf(stderr, "video-stream failed: %s\n", aico::frame_service_status_to_string(status));
            return 1;
        }
        return 0;
    }

    if (strcmp(command, "latest-frame") == 0 || strcmp(command, "screenshot") == 0) {
        aico::FrameResult frame;
        aico::FrameServiceStatus status = client.latest_frame(0, 0, &frame);
        if (status != aico::FrameServiceStatus::OK) {
            fprintf(stderr, "%s failed: %s\n", command, aico::frame_service_status_to_string(status));
            return 1;
        }
        if (strcmp(command, "latest-frame") == 0) {
            if (out_path && !write_file(out_path, frame.data)) {
                fprintf(stderr, "failed to write %s\n", out_path);
                return 1;
            }
        } else {
            std::vector<uint8_t> bmp;
            if (!aico::encode_frame_to_bmp(frame.metadata, frame.data, &bmp)) {
                fprintf(stderr, "failed to encode screenshot\n");
                return 1;
            }
            if (out_path && !write_file(out_path, bmp)) {
                fprintf(stderr, "failed to write %s\n", out_path);
                return 1;
            }
        }
        printf("seq=%llu width=%u height=%u pixel_format=%s bytes=%llu stale=%s\n",
               static_cast<unsigned long long>(frame.metadata.seq),
               frame.metadata.width,
               frame.metadata.height,
               frame.metadata.pixel_format.c_str(),
               static_cast<unsigned long long>(frame.metadata.bytes),
               frame.metadata.stale ? "true" : "false");
        return 0;
    }

    if (strcmp(command, "list-frames") == 0) {
        aico::FrameListResult list;
        aico::FrameServiceStatus status = client.list_frames(8, &list);
        if (status != aico::FrameServiceStatus::OK) {
            fprintf(stderr, "list-frames failed: %s\n", aico::frame_service_status_to_string(status));
            return 1;
        }
        for (size_t i = 0; i < list.frames.size(); ++i) {
            printf("seq=%llu width=%u height=%u bytes=%llu stale=%s\n",
                   static_cast<unsigned long long>(list.frames[i].seq),
                   list.frames[i].width,
                   list.frames[i].height,
                   static_cast<unsigned long long>(list.frames[i].bytes),
                   list.frames[i].stale ? "true" : "false");
        }
        return 0;
    }

    if (strcmp(command, "restart") == 0) {
        aico::FrameServiceStatus status = client.restart();
        if (status != aico::FrameServiceStatus::OK) {
            fprintf(stderr, "restart failed: %s\n", aico::frame_service_status_to_string(status));
            return 1;
        }
        printf("ok\n");
        return 0;
    }

    usage(argv[0]);
    return 2;
}
