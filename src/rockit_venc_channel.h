#pragma once

extern "C" {
#include "rk_mpi_venc.h"
}

namespace aico {

// Rockit can return success for an already-created channel in this process.
// JPEG screenshots and video must share one ownership registry.
RK_S32 create_venc_channel(VENC_CHN* channel, const VENC_CHN_ATTR_S& attributes);
void destroy_venc_channel(VENC_CHN channel);
bool compatible_video_modules();

}  // namespace aico
