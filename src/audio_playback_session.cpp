#include "audio_playback_session.h"
#include "aico_log.h"
#include <algorithm>
#include <chrono>
#include <cmath>
#include <stdio.h>
#include <thread>

namespace aico {

namespace {

// Keep the level detector on the audio clock, not on provider packet boundaries.
// Only the playback worker owns this state, for the lifetime of one session.
class PlaybackNormalizer {
public:
    explicit PlaybackNormalizer(const AudioFormat& fmt)
        : channels_(fmt.channels),
          window_bytes_(fmt.bit_width == 16 && (channels_ == 1 || channels_ == 2)
                            ? (fmt.sample_rate / 50) * channels_ * 2 : 0) {}

    void process(std::vector<uint8_t>& pcm, bool final) {
        if (!window_bytes_) return;
        if (!pending_.empty()) {
            pcm.insert(pcm.begin(), pending_.begin(), pending_.end());
            pending_.clear();
        }
        // Buffer less than 20 ms, including any split PCM frame. On EOF play
        // the short last window without padding or extending the stream.
        if (!final) {
            const size_t complete = pcm.size() - pcm.size() % window_bytes_;
            pending_.assign(pcm.begin() + complete, pcm.end());
            pcm.resize(complete);
        }
        for (size_t pos = 0; pos < pcm.size(); pos += window_bytes_) {
            normalize_window(pcm.data() + pos, std::min(window_bytes_, pcm.size() - pos));
        }
    }

private:
    static int read_sample(const uint8_t* p) {
        return static_cast<int16_t>(p[0] | (p[1] << 8));
    }

    void normalize_window(uint8_t* pcm, size_t bytes) {
        const float kTargetRms = 11627.0f;  // -9 dBFS
        const float kNoiseFloor = 104.0f;  // -50 dBFS
        const float kMaxGain = 8.0f;
        const float kPeakLimit = 30000.0f;
        const size_t frames = bytes / (2 * channels_);
        if (!frames) return;

        uint64_t energy = 0;
        int peak = 0;
        for (size_t i = 0; i < frames * channels_; ++i) {
            const int sample = read_sample(pcm + 2 * i);
            energy += sample * sample;
            peak = std::max(peak, std::abs(sample));
        }
        const float power = static_cast<float>(energy) / (frames * channels_);
        // Hold through pauses. Follow louder speech quickly, but recover over
        // several syllables so quiet word endings don't pump up the gain.
        if (power >= kNoiseFloor * kNoiseFloor) {
            if (power_ == 0) {
                power_ = power;
                gain_ = std::min(kMaxGain, kTargetRms / std::sqrt(power_));
            } else {
                power_ += (power - power_) * (power > power_ ? 0.35f : 0.04f);
            }
        }
        if (power_ == 0) return;

        // Limit both ends of the ramp against the unscaled peak. Stereo
        // channels share the same gain so their balance cannot shift.
        const float ceiling = std::min(kMaxGain, kPeakLimit / std::max(1, peak));
        const float start = std::min(gain_, ceiling);
        gain_ = std::min(kTargetRms / std::sqrt(power_), ceiling);
        const float step = (gain_ - start) / frames;
        for (size_t i = 0; i < frames; ++i) {
            const float gain = start + step * (i + 1);
            for (size_t ch = 0; ch < channels_; ++ch, pcm += 2) {
                const int16_t sample = static_cast<int16_t>(std::lround(read_sample(pcm) * gain));
                pcm[0] = static_cast<uint8_t>(sample);
                pcm[1] = static_cast<uint8_t>(static_cast<uint16_t>(sample) >> 8);
            }
        }
    }

    const size_t channels_;
    const size_t window_bytes_;
    std::vector<uint8_t> pending_;
    float power_ = 0;
    float gain_ = 1;
};

}  // namespace

const size_t AudioPlaybackSession::kMaxQueueChunks;

AudioPlaybackSession::AudioPlaybackSession(uint64_t session_id, const AudioFormat& fmt)
    : session_id_(session_id),
      fmt_(fmt),
      queue_bytes_(0),
      max_queue_bytes_(playback_queue_byte_limit(fmt)),
      stopped_(false),
      final_received_(false),
      joined_(false) {}

AudioPlaybackSession::~AudioPlaybackSession() {
    stop();
}

bool AudioPlaybackSession::start() {
    AudioConfig cfg;
    cfg.sample_rate = static_cast<int>(fmt_.sample_rate);
    cfg.channels    = static_cast<int>(fmt_.channels);
    cfg.bit_width   = static_cast<int>(fmt_.bit_width);

    {
        std::lock_guard<std::mutex> player_lock(player_mutex_);
        if (!player_.init(cfg)) {
            AICO_LOG_ERROR("playback", "player_init_failed", "session_id=%llu",
                            static_cast<unsigned long long>(session_id_));
            return false;
        }
    }

    playback_thread_ = std::thread(&AudioPlaybackSession::playback_loop, this);
    return true;
}

void AudioPlaybackSession::stop() {
    if (stopped_.exchange(true)) return;
    {
        // Publish the stop through mutex_ before notifying. playback_loop()
        // evaluates its wait predicate while holding mutex_, and only releases
        // it atomically once it is enqueued on cv_. Without this barrier a
        // notify_all() can land after the predicate read but before the
        // enqueue, where it is dropped -- leaving the loop asleep forever and
        // the join() below blocked for good.
        std::lock_guard<std::mutex> lock(mutex_);
    }
    cv_.notify_all();
    std::lock_guard<std::mutex> lock(join_mutex_);
    if (!joined_ && playback_thread_.joinable()) {
        playback_thread_.join();
        joined_ = true;
    }
}

bool AudioPlaybackSession::set_volume(int volume) {
    if (stopped_.load()) return false;
    std::lock_guard<std::mutex> player_lock(player_mutex_);
    if (stopped_.load()) return false;
    return player_.set_volume(volume);
}

int AudioPlaybackSession::get_volume() const {
    std::lock_guard<std::mutex> player_lock(player_mutex_);
    return player_.get_volume();
}

size_t AudioPlaybackSession::queued_bytes() const {
    std::lock_guard<std::mutex> lock(mutex_);
    return queue_bytes_;
}

AicoServiceStatus AudioPlaybackSession::push_chunk(const uint8_t* data, size_t len,
                                                    bool is_final) {
    if (stopped_.load()) return AicoServiceStatus::SESSION_NOT_FOUND;

    std::unique_lock<std::mutex> lock(mutex_);
    if (stopped_.load() || final_received_) return AicoServiceStatus::SESSION_NOT_FOUND;

    if (len > max_queue_bytes_) return AicoServiceStatus::TIMEOUT;
    while (queue_.size() >= kMaxQueueChunks ||
           queue_bytes_ > max_queue_bytes_ - len) {
        // Apply back-pressure without ever allowing a producer to cross the
        // hard queue bound. A timeout is reported explicitly so callers can
        // account for a saturated playback path instead of silently growing
        // the queue.
        const bool woke = cv_.wait_for(
            lock, std::chrono::milliseconds(200),
            [this, len] {
                return (queue_.size() < kMaxQueueChunks &&
                        queue_bytes_ <= max_queue_bytes_ - len) ||
                       final_received_ || stopped_.load();
            });
        if (final_received_ || stopped_.load()) {
            return AicoServiceStatus::SESSION_NOT_FOUND;
        }
        if (!woke && (queue_.size() >= kMaxQueueChunks ||
                      queue_bytes_ > max_queue_bytes_ - len)) {
            return AicoServiceStatus::TIMEOUT;
        }
    }

    if (data && len > 0) {
        queue_.push(std::vector<uint8_t>(data, data + len));
        queue_bytes_ += len;
    }
    if (is_final) final_received_ = true;
    if (is_final) {
        cv_.notify_all();
    } else {
        cv_.notify_one();
    }
    return AicoServiceStatus::OK;
}

void AudioPlaybackSession::wait_until_done() {
    std::lock_guard<std::mutex> lock(join_mutex_);
    if (!joined_ && playback_thread_.joinable()) {
        playback_thread_.join();
        joined_ = true;
    }
}

void AudioPlaybackSession::playback_loop() {
    PlaybackNormalizer normalizer(fmt_);
    size_t last_played_chunk_bytes = 0;
    while (!stopped_.load()) {
        std::vector<uint8_t> chunk;
        bool final_and_drained = false;
        {
            std::unique_lock<std::mutex> lock(mutex_);
            cv_.wait(lock, [this] {
                return !queue_.empty() || final_received_ || stopped_.load();
            });

            if (stopped_.load()) {
                AICO_LOG_INFO("playback", "interrupted_before_drain", "session_id=%llu",
                               static_cast<unsigned long long>(session_id_));
                std::lock_guard<std::mutex> player_lock(player_mutex_);
                player_.stop();
                return;
            }

            if (!queue_.empty()) {
                chunk = std::move(queue_.front());
                queue_.pop();
                // Keep accounting defensive for test fixtures or older
                // callers that may have populated the legacy chunk queue
                // without updating the byte counter.
                if (queue_bytes_ >= chunk.size()) {
                    queue_bytes_ -= chunk.size();
                } else {
                    queue_bytes_ = 0;
                }
                cv_.notify_one();  // wake push_chunk back-pressure waiter
            } else if (final_received_) {
                final_and_drained = true;
            }
        }

        // Normalize once, outside both locks and the SendFrame retry loop.
        normalizer.process(chunk, final_and_drained);
        while (!chunk.empty() && !stopped_.load()) {
            std::lock_guard<std::mutex> player_lock(player_mutex_);
            if (stopped_.load()) break;
            if (player_.play(chunk.data(), static_cast<uint32_t>(chunk.size()))) {
                // A short normalizer flush must not shorten the AO drain grace.
                last_played_chunk_bytes = final_and_drained
                    ? std::max(last_played_chunk_bytes, chunk.size()) : chunk.size();
                break;
            }
            // SendFrame uses 100ms timeout; retry until stopped or success.
        }

        if (final_and_drained) {
            std::unique_lock<std::mutex> lock(mutex_);
            cv_.wait_for(lock,
                         playback_tail_drain_grace(fmt_, last_played_chunk_bytes),
                         [this] { return stopped_.load(); });
            if (stopped_.load()) {
                AICO_LOG_INFO("playback", "interrupted_during_final_drain", "session_id=%llu",
                               static_cast<unsigned long long>(session_id_));
                std::lock_guard<std::mutex> player_lock(player_mutex_);
                player_.stop();
                return;
            }
            AICO_LOG_INFO("playback", "drain_completed", "session_id=%llu",
                           static_cast<unsigned long long>(session_id_));
            break;
        }
    }

    if (stopped_.load()) {
        AICO_LOG_INFO("playback", "interrupted", "session_id=%llu",
                       static_cast<unsigned long long>(session_id_));
    }

    // Tear down hardware from the same thread that called SendFrame — safe.
    {
        std::lock_guard<std::mutex> player_lock(player_mutex_);
        player_.stop();
    }
}

}  // namespace aico
