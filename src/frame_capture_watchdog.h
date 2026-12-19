#pragma once

#include <atomic>
#include <chrono>

namespace aico {

// One writer (the capture worker), independent readers (health and main).
// Never take a worker or SDK lock to find out whether the worker is stuck.
class FrameCaptureWatchdog {
public:
    using Clock = std::chrono::steady_clock;

    // Allow for the RK628's ~11 s PHY retraining inside a single STREAMON.
    enum class Status { Healthy, Stalled, Restart };

    void progress(Clock::time_point now = Clock::now()) { since_.store(now); }
    void waiting() { since_.store(Clock::time_point{}); }

    Status status(Clock::time_point now = Clock::now()) const {
        const auto since = since_.load();
        if (since == Clock::time_point{}) return Status::Healthy;
        if (now - since >= std::chrono::seconds(30)) return Status::Restart;
        if (now - since >= std::chrono::seconds(15)) return Status::Stalled;
        return Status::Healthy;
    }

private:
    std::atomic<Clock::time_point> since_{Clock::time_point{}};
};

}  // namespace aico
