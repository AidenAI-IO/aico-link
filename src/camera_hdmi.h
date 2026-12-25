#pragma once

#include "aico_sdk.h"
#include <linux/v4l2-subdev.h>

namespace aico {

// Internal HDMI operations shared by CameraCapture and the frame service.
// The service owns the subdevice across negotiation, STREAMON and STREAMOFF.
int push_edid(int subdev_fd, const CameraConfig& config);
bool clear_edid(int subdev_fd, const char* subdev_device);
int query_and_set_timings(int subdev_fd, const char* subdev_device,
                          struct v4l2_dv_timings* timings);
bool timings_match_request(const CameraConfig& config, const struct v4l2_dv_timings& timings);

}  // namespace aico
