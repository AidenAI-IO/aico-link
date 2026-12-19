#include "frame_dma_buffer.h"
#include "aico_log.h"
#include "frame_jpeg_encoder.h"
#include "frame_processing.h"
#include "frame_timing.h"
#include "rockit_system.h"
#include "im2d.h"
#include <algorithm>
#include <cstring>
#include <limits>
#include <mutex>

extern "C" {
#include "rk_mpi_cal.h"
#include "rk_mpi_mb.h"
#include "rk_mpi_sys.h"
}

namespace aico {

class FrameDmaPool::State : public std::enable_shared_from_this<FrameDmaPool::State> {
public:
    // Two video readers, a slow raw reader and a screenshot may retain four
    // distinct frames. Keep room for the published frame and the next copy.
    static const size_t kSlots = 6;
    struct Slot {
        MB_BLK block = nullptr;
        rga_buffer_handle_t handle = 0;
        bool used = false;
    };

    // RGA2 has no MMU. Keep one contiguous RGB destination per live pool,
    // independent of the camera/video slots. The handle imports a byte range,
    // not a layout, so a smaller crop can reuse it with a different pitch.
    struct RgbScratch {
        MB_BLK block = nullptr;
        rga_buffer_handle_t handle = 0;
        uint32_t capacity = 0;

        void reset() {
            if (handle) releasebuffer_handle(handle);
            if (block) RK_MPI_SYS_MmzFree(block);
            handle = 0;
            block = nullptr;
            capacity = 0;
        }

        bool allocate(uint32_t bytes) {
            reset();  // Never hold both sizes against the limited CMA budget.
            if (RK_MPI_SYS_MmzAlloc_Cached(&block, nullptr, nullptr, bytes) == RK_SUCCESS && block) {
                handle = importbuffer_fd(RK_MPI_MB_Handle2Fd(block), static_cast<int>(bytes));
            }
            if (!handle) {
                reset();
                return false;
            }
            capacity = bytes;
            return true;
        }
    };

    ~State() {
        scratch.reset();
        for (size_t i = 0; i < kSlots; ++i) {
            if (slots[i].handle) releasebuffer_handle(slots[i].handle);
            if (slots[i].block) RK_MPI_MB_ReleaseMB(slots[i].block);
        }
        if (pool != MB_INVALID_POOLID) RK_MPI_MB_DestroyPool(pool);
        if (system_acquired) release_rockit_system();
    }

    bool init(uint32_t w, uint32_t h) {
        if (w == 0 || h == 0 || (w & 1U) || (h & 1U) ||
            w > 4096 || h > 4096 || !acquire_rockit_system()) return false;
        system_acquired = true;
        width = w;
        height = h;
        PIC_BUF_ATTR_S picture{};
        picture.u32Width = w;
        picture.u32Height = (h + 15U) & ~15U;
        picture.enPixelFormat = RK_FMT_YUV420SP;
        picture.enCompMode = COMPRESS_MODE_NONE;
        MB_PIC_CAL_S layout{};
        if (RK_MPI_CAL_COMM_GetPicBufferSize(&picture, &layout) != RK_SUCCESS)
            return false;
        stride = RK_MPI_CAL_COMM_GetHorStride(layout.u32VirWidth, RK_FMT_YUV420SP);
        virtual_height = layout.u32VirHeight;
        virtual_width = layout.u32VirWidth;
        bytes = layout.u32MBSize;
        if (stride < w || virtual_height < h || (virtual_height & 15U) ||
            static_cast<uint64_t>(stride) * virtual_height * 3U / 2U > bytes)
            return false;
        MB_POOL_CONFIG_S config{};
        config.u64MBSize = bytes;
        config.u32MBCnt = kSlots;
        config.enAllocType = MB_ALLOC_TYPE_DMA;
        config.enRemapMode = MB_REMAP_MODE_CACHED;
        config.enDmaType = MB_DMA_TYPE_CMA;
        config.bPreAlloc = RK_TRUE;
        pool = RK_MPI_MB_CreatePool(&config);
        if (pool == MB_INVALID_POOLID) return false;
        for (size_t i = 0; i < kSlots; ++i) {
            slots[i].block = RK_MPI_MB_GetMB(pool, bytes, RK_FALSE);
            if (!slots[i].block) return false;
            void* ptr = RK_MPI_MB_Handle2VirAddr(slots[i].block);
            if (!ptr) return false;
            std::memset(ptr, 0, bytes);
            if (RK_MPI_SYS_MmzFlushCache(slots[i].block, RK_FALSE) != RK_SUCCESS)
                return false;
            slots[i].handle = importbuffer_fd(RK_MPI_MB_Handle2Fd(slots[i].block),
                                               static_cast<int>(bytes));
            if (!slots[i].handle) return false;
        }
        AICO_LOG_INFO("capture", "dma_pool_ready",
                       "width=%u height=%u stride=%u virtual_height=%u slots=%zu bytes_per_slot=%u",
                       w, h, stride, virtual_height, kSlots, bytes);
        return true;
    }

    class Image : public FrameImage {
    public:
        Image(const std::shared_ptr<State>& state, size_t index, uint64_t pts)
            : state_(state), index_(index), pts_(pts), quality_(0) {}
        ~Image() {
            std::lock_guard<std::mutex> lock(state_->mutex);
            state_->slots[index_].used = false;
        }

        bool active_area(FrameActiveArea* area) const override {
            FrameLumaView view{};
            return luma_view(&view) && detect_luma_active_area(view.data, view.bytes,
                state_->width, state_->height, view.stride, area);
        }

        bool luma_view(FrameLumaView* view) const override {
            // RGA has finished writing before publication. All subsequent
            // readers share one cache invalidation for this immutable image,
            // never for the slot's next occupant.
            std::lock_guard<std::mutex> lock(mutex_);
            if (!cpu_data_) {
                const MB_BLK block = state_->slots[index_].block;
                if (RK_MPI_SYS_MmzFlushCache(block, RK_TRUE) != RK_SUCCESS) return false;
                cpu_data_ = static_cast<const uint8_t*>(RK_MPI_MB_Handle2VirAddr(block));
                if (!cpu_data_) return false;
            }
            *view = {cpu_data_, static_cast<size_t>(state_->stride) * state_->height, state_->stride, 1};
            return true;
        }

        bool dma_view(FrameDmaView* view) const override {
            if (!view) return false;
            view->handle = state_->slots[index_].block;
            view->virtual_width = state_->virtual_width;
            view->virtual_height = state_->virtual_height;
            return true;
        }

        bool nv12_view(FrameNV12View* view) const override {
            FrameLumaView luma{};
            if (!luma_view(&luma)) return false;
            *view = {luma.data, luma.data + static_cast<size_t>(luma.stride) * state_->virtual_height,
                     state_->width, state_->height, luma.stride};
            return true;
        }

        bool copy_raw(std::vector<uint8_t>* output) const override {
            FrameNV12View view{};
            if (!output || !nv12_view(&view)) return false;
            copy_nv12_view(view, output);
            return true;
        }

        bool resize_rgb(const FrameMetadata& crop, uint32_t w, uint32_t h,
                        std::vector<uint8_t>* output, FrameTiming* timing) const override {
            if (w < 2 || h < 2 || w > 1280 || h > 1280 ||
                !crop.width || !crop.height || crop.width > state_->width || crop.height > state_->height ||
                crop.crop_x > state_->width - crop.width || crop.crop_y > state_->height - crop.height ||
                ((crop.crop_x | crop.crop_y | crop.width | crop.height) & 1U)) return false;

            // Serialize through the last row copy, without taking the slot
            // mutex that the capture worker needs to publish the next frame.
            std::lock_guard<std::mutex> lock(state_->scratch_mutex);
            auto& scratch = state_->scratch;
            const uint32_t pitch = (w + 15U) & ~15U;
            const uint32_t bytes = pitch * h * 3;
            const bool reused = scratch.capacity >= bytes;
            if (!reused && !scratch.allocate(bytes)) return false;
            const auto src = wrapbuffer_handle(state_->slots[index_].handle, state_->width, state_->height,
                                               RK_FORMAT_YCbCr_420_SP, state_->stride, state_->virtual_height);
            auto dst = wrapbuffer_handle(scratch.handle, w, h, RK_FORMAT_RGB_888, pitch, h);
            dst.color_space_mode = IM_YUV_TO_RGB_BT601_LIMIT;
            const im_rect from = {static_cast<int>(crop.crop_x), static_cast<int>(crop.crop_y),
                                  static_cast<int>(crop.width), static_cast<int>(crop.height)};
            const im_rect to = {0, 0, static_cast<int>(w), static_cast<int>(h)};
            if (imcheck(src, dst, from, to) != IM_STATUS_NOERROR ||
                improcess(src, dst, {}, from, to, {}, IM_SYNC) != IM_STATUS_SUCCESS ||
                RK_MPI_SYS_MmzFlushCache(scratch.block, RK_TRUE) != RK_SUCCESS) {
                scratch.reset();
                return false;
            }
            const auto* rgb = static_cast<const uint8_t*>(RK_MPI_MB_Handle2VirAddr(scratch.block));
            if (!rgb) {
                scratch.reset();
                return false;
            }
            output->resize(w * h * 3);
            for (uint32_t row = 0; row < h; ++row)
                std::memcpy(output->data() + row*w*3, rgb + row*pitch*3, w*3);
            if (timing) timing->rga_reused = reused;
            return true;
        }

        bool encode_jpeg(int quality, std::vector<uint8_t>* output, FrameTiming* timing) const override {
            if (!output) return false;
            // One encoded result per immutable frame bounds memory and shares
            // work between subscribers and screenshots with matching quality.
            std::lock_guard<std::mutex> lock(mutex_);
            quality = std::max(1, std::min(99, quality));
            if (quality_ != quality || jpeg_.empty()) {
                std::vector<uint8_t> encoded;
                if (!encode_nv12_dma_to_jpeg(state_->slots[index_].block,
                                              state_->width, state_->height,
                                              state_->virtual_width, state_->virtual_height,
                                              pts_, quality, &encoded, 0, 0, 0, 0, timing)) return false;
                jpeg_.swap(encoded);
                quality_ = quality;
            }
            *output = jpeg_;
            return true;
        }

        bool encode_jpeg_crop(int quality, uint32_t x, uint32_t y,
                              uint32_t width, uint32_t height,
                              std::vector<uint8_t>* output, FrameTiming* timing) const override {
            return encode_nv12_dma_to_jpeg(state_->slots[index_].block,
                                           state_->width, state_->height,
                                           state_->virtual_width, state_->virtual_height,
                                           pts_, quality, output, x, y, width, height, timing);
        }
    private:
        std::shared_ptr<State> state_;
        size_t index_;
        uint64_t pts_;
        mutable std::mutex mutex_;
        mutable const uint8_t* cpu_data_ = nullptr;
        mutable int quality_;
        mutable std::vector<uint8_t> jpeg_;
    };

    std::shared_ptr<const FrameImage> copy(const VideoFrame& frame, int fd, bool nv16_to_nv12) {
        if (fd < 0 || frame.stride < width || (frame.stride & 3U) ||
            frame.plane_count != 1 ||
            static_cast<uint64_t>(frame.stride) * height * (nv16_to_nv12 ? 4U : 3U) / 2U > frame.length ||
            frame.buffer_capacity > static_cast<uint64_t>(std::numeric_limits<int>::max()))
            return {};
        size_t index = kSlots;
        {
            std::lock_guard<std::mutex> lock(mutex);
            for (size_t i = 0; i < kSlots; ++i) {
                if (!slots[i].used) {
                    slots[i].used = true;
                    index = i;
                    break;
                }
            }
        }
        if (index == kSlots) return {};  // Slow readers never block camera DMA.
        std::shared_ptr<const FrameImage> image(new Image(shared_from_this(), index, frame.timestamp));
        const rga_buffer_handle_t source_handle = importbuffer_fd(fd, static_cast<int>(frame.buffer_capacity));
        if (!source_handle) return {};
        const int source_format = nv16_to_nv12 ? RK_FORMAT_YCbCr_422_SP : RK_FORMAT_YCbCr_420_SP;
        const rga_buffer_t source = wrapbuffer_handle(source_handle, width, height,
                                                       source_format, frame.stride, height);
        const rga_buffer_t destination = wrapbuffer_handle(slots[index].handle, width, height,
                                                            RK_FORMAT_YCbCr_420_SP, stride, virtual_height);
        const IM_STATUS status = nv16_to_nv12
            ? imcvtcolor(source, destination, source_format, RK_FORMAT_YCbCr_420_SP)
            : imcopy(source, destination);
        releasebuffer_handle(source_handle);
        if (status != IM_STATUS_SUCCESS) {
            AICO_LOG_WARN("capture", "dma_copy_failed", "status=%d error=%s", status, imStrError(status));
            return {};
        }
        return image;
    }

    uint32_t width = 0, height = 0, stride = 0, virtual_width = 0, virtual_height = 0, bytes = 0;
    MB_POOL pool = MB_INVALID_POOLID;
    bool system_acquired = false;
    Slot slots[kSlots];
    std::mutex mutex;
    RgbScratch scratch;
    std::mutex scratch_mutex;
};

FrameDmaPool::FrameDmaPool() : unavailable_(false) {}
FrameDmaPool::~FrameDmaPool() {}

std::shared_ptr<const FrameImage> FrameDmaPool::copy_frame(const VideoFrame& frame, int dma_fd, bool nv16_to_nv12) {
    if (unavailable_ || dma_fd < 0 || !frame_dma_capture_enabled()) return {};
    if (!state_ || state_->width != frame.width || state_->height != frame.height) {
        state_.reset(new State());
        if (!state_->init(frame.width, frame.height)) {
            state_.reset();
            unavailable_ = true;
            AICO_LOG_WARN("capture", "dma_pool_unavailable", "using_cpu_copy=1");
            return {};
        }
    }
    return state_->copy(frame, dma_fd, nv16_to_nv12);
}

void FrameDmaPool::reset() {
    state_.reset();
    unavailable_ = false;
}

}  // namespace aico
