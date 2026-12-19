#pragma once

#include <stdint.h>
#include <string>

namespace aico {

struct Rk628SignalSnapshot {
    uint32_t scdc_before = 0;
    uint32_t scdc_after = 0;
    uint32_t width = 0;
    uint32_t height = 0;
    uint32_t htotal = 0;
    uint32_t vtotal = 0;
    uint32_t clock_count = 0;
    uint32_t avi_vic = 0;
};

bool rk628_same_locked_mode(const Rk628SignalSnapshot& baseline,
                            const Rk628SignalSnapshot& current);

// Partial lock or a live measured timing can be a transient training state.
bool rk628_signal_absent(const Rk628SignalSnapshot& current);

// Read only selected status registers through Linux regmap debugfs. Returns an
// errno value; unavailable diagnostics must never prevent capture or recovery.
int read_rk628_signal_snapshot(const std::string& regmap_directory,
                               Rk628SignalSnapshot* snapshot);

}  // namespace aico
