#include "rockit_venc_channel.h"
#include "aico_log.h"

#include <cstdio>
#include <cstdlib>
#include <mutex>
#include <string>

namespace aico {
namespace {
struct Channels {
    std::mutex mutex;
    bool used[VENC_MAX_CHN_NUM]{};
};
Channels& channels() {
    static Channels* registry = new Channels();
    return *registry;
}
unsigned int module_page_size(const char* name) {
    const std::string path = std::string("/sys/module/") + name + "/parameters/aico_page_size";
    FILE* file = std::fopen(path.c_str(), "r");
    if (!file) return 0;
    unsigned int size = 0;
    if (std::fscanf(file, "%u", &size) != 1) size = 0;
    std::fclose(file);
    return size;
}
}  // namespace

RK_S32 create_venc_channel(VENC_CHN* channel, const VENC_CHN_ATTR_S& attributes) {
    Channels& registry = channels();
    std::lock_guard<std::mutex> lock(registry.mutex);
    int preferred = 0;
    const char* option = std::getenv("FRAME_SERVICE_VENC_CHANNEL");
    if (option) {
        char* end = nullptr;
        const long value = std::strtol(option, &end, 10);
        if (end && !*end && value >= 0 && value < VENC_MAX_CHN_NUM) preferred = value;
    }
    RK_S32 result = RK_ERR_VENC_BUSY;
    for (int index = -1; index < VENC_MAX_CHN_NUM; ++index) {
        const int candidate = index < 0 ? preferred : index;
        if ((index >= 0 && candidate == preferred) || registry.used[candidate]) continue;
        result = RK_MPI_VENC_CreateChn(candidate, &attributes);
        if (result == RK_SUCCESS) {
            registry.used[candidate] = true;
            *channel = candidate;
            return result;
        }
        if (result != RK_ERR_VENC_EXIST && result != RK_ERR_VENC_BUSY) return result;
    }
    return result;
}

void destroy_venc_channel(VENC_CHN channel) {
    Channels& registry = channels();
    std::lock_guard<std::mutex> lock(registry.mutex);
    RK_MPI_VENC_DestroyChn(channel);
    registry.used[channel] = false;
}

bool compatible_video_modules() {
    const unsigned int venc = module_page_size("mpp_vcodec");
    const unsigned int rockit = module_page_size("rockit");
    if (venc > 0 && venc == rockit) return true;
    AICO_LOG_WARN("venc", "kernel_abi_unsupported", "mpp_page_size=%u rockit_page_size=%u", venc, rockit);
    return false;
}
}  // namespace aico
