#include "rk628_signal_diagnostics.h"

#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <unistd.h>
#include <vector>

namespace aico {
namespace {

struct RegisterRange { uint32_t first, last; };

int read_register(int fd, const std::vector<RegisterRange>& ranges,
                  uint32_t address, uint32_t* value) {
    // RK628 uses 32-bit registers at stride 4. Linux prints each as
    // "aaaaa: vvvvvvvv\n". Resolve holes using debugfs's printable ranges,
    // then pread exactly one line, avoiding a dump of unrelated registers.
    const size_t line_size = 16;
    uint64_t rows = 0;
    for (size_t i = 0; i < ranges.size(); ++i) {
        const RegisterRange& range = ranges[i];
        if (address >= range.first && address <= range.last) {
            char line[line_size + 1] = {};
            const off_t offset = static_cast<off_t>(
                (rows + (address - range.first) / 4U) * line_size);
            const ssize_t count = pread(fd, line, line_size, offset);
            if (count < 0) return errno;
            unsigned int actual_address = 0, actual_value = 0;
            char newline = 0;
            if (count != static_cast<ssize_t>(line_size) ||
                sscanf(line, "%x: %8x%c", &actual_address, &actual_value, &newline) != 3 ||
                actual_address != address || newline != '\n') return EIO;
            *value = actual_value;
            return 0;
        }
        rows += (range.last - range.first) / 4U + 1;
    }
    return ENOENT;
}

}  // namespace

bool rk628_signal_absent(const Rk628SignalSnapshot& current) {
    return ((current.scdc_before | current.scdc_after) & 0xf00) == 0 &&
           !current.width && !current.height && !current.clock_count;
}

bool rk628_same_locked_mode(const Rk628SignalSnapshot& baseline,
                            const Rk628SignalSnapshot& current) {
    const uint32_t locks = 0xf00;
    return (baseline.scdc_before & baseline.scdc_after &
            current.scdc_before & current.scdc_after & locks) == locks &&
           baseline.width && baseline.height && baseline.htotal && baseline.vtotal &&
           baseline.width == current.width && baseline.height == current.height &&
           baseline.htotal == current.htotal && baseline.vtotal == current.vtotal &&
           baseline.avi_vic == current.avi_vic && baseline.clock_count && current.clock_count &&
           baseline.clock_count <= current.clock_count + 1 &&
           current.clock_count <= baseline.clock_count + 1;
}

int read_rk628_signal_snapshot(const std::string& directory, Rk628SignalSnapshot* snapshot) {
    if (!snapshot) return EINVAL;
    FILE* file = fopen((directory + "/range").c_str(), "r");
    if (!file) return errno;
    std::vector<RegisterRange> ranges;
    char line[64];
    int error = 0;
    while (fgets(line, sizeof(line), file)) {
        unsigned int first = 0, last = 0;
        char newline = 0;
        if (sscanf(line, "%x-%x%c", &first, &last, &newline) != 3 || newline != '\n' ||
            first > last || first % 4 || last % 4 || last > 0xfffff ||
            (!ranges.empty() && first <= ranges.back().last) || ranges.size() >= 256) {
            error = EINVAL;
            break;
        }
        ranges.push_back(RegisterRange{first, last});
    }
    if (ferror(file)) error = EIO;
    fclose(file);
    if (error) return error;
    const int fd = open((directory + "/registers").c_str(), O_RDONLY | O_CLOEXEC);
    if (fd < 0) return errno;
    // Register definitions follow the vendored rk628_hdmirx.h. SCDC bits
    // 8..11 are the clock/data locks; AVI VIC can outlive real pixel lock.
    const uint32_t addresses[] = {
        0x30824, 0x30150, 0x30168, 0x3014c, 0x30170, 0x3009c, 0x303a4, 0x30824
    };
    uint32_t values[8] = {};
    for (size_t i = 0; i < 8 && !error; ++i) {
        error = read_register(fd, ranges, addresses[i], &values[i]);
    }
    close(fd);
    if (error) return error;
    Rk628SignalSnapshot result;
    result.scdc_before = values[0];
    result.width = values[1] & 0xffff;
    result.height = values[2] & 0xffff;
    result.htotal = values[3] >> 16;
    result.vtotal = values[4] & 0xffff;
    result.clock_count = values[5] & 0xffff;
    result.avi_vic = (values[6] >> 24) & 0x7f;
    result.scdc_after = values[7];
    *snapshot = result;
    return 0;
}

}  // namespace aico
