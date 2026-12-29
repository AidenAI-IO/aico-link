#pragma once

#include <string>

namespace aico {

// Apply the persistent RK628 profile before STREAMON. Unless forced, avoid
// an HPD pulse if the driver already advertises the requested profile.
bool prepare_rk628_hdmi_mode(
    int fd, const std::string& mode_file, const std::string& edid_directory,
    bool force, int (*ioctl_fn)(int, unsigned long, void*) = nullptr);

}  // namespace aico
