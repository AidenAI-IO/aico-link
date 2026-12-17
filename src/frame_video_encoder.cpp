#include "frame_video_encoder.h"
#include "aico_log.h"
#include "rockit_system.h"
#include "rockit_venc_channel.h"

extern "C" {
#include "rk_mpi_mb.h"
}

namespace aico {
class FrameVideoEncoder::State {
public:
    bool acquired = false;
    VENC_CHN channel = -1;
    uint32_t width = 0, height = 0;
    std::string codec;
    ~State() {
        if (channel >= 0) {
            RK_MPI_VENC_StopRecvFrame(channel);
            destroy_venc_channel(channel);
        }
        if (acquired) release_rockit_system();
    }
    bool open(const FrameMetadata& metadata, const FrameDmaView& dma,
              const std::string& format, uint32_t fps, uint32_t bitrate) {
        codec = format;
        const bool hevc = codec == "h265";
        if (!compatible_video_modules() || !acquire_rockit_system()) return false;
        acquired = true;
        VENC_CHN_ATTR_S attr{};
        attr.stVencAttr.enType = hevc ? RK_VIDEO_ID_HEVC : RK_VIDEO_ID_AVC;
        attr.stVencAttr.enPixelFormat = RK_FMT_YUV420SP;
        attr.stVencAttr.u32MaxPicWidth = attr.stVencAttr.u32PicWidth = metadata.width;
        attr.stVencAttr.u32MaxPicHeight = attr.stVencAttr.u32PicHeight = metadata.height;
        attr.stVencAttr.u32VirWidth = dma.virtual_width;
        attr.stVencAttr.u32VirHeight = dma.virtual_height;
        attr.stVencAttr.u32Profile = hevc ? static_cast<RK_U32>(H265E_PROFILE_MAIN)
                                        : static_cast<RK_U32>(H264E_PROFILE_BASELINE);
        if (!hevc) attr.stVencAttr.stAttrH264e.u32Level = 40;  // 1080p30.
        attr.stVencAttr.bByFrame = RK_TRUE;
        attr.stVencAttr.u32StreamBufCnt = 2;
        attr.stVencAttr.u32BufSize = metadata.width * metadata.height;
        attr.stGopAttr.enGopMode = VENC_GOPMODE_NORMALP;
        attr.stRcAttr.enRcMode = hevc ? VENC_RC_MODE_H265CBR : VENC_RC_MODE_H264CBR;
        // Both codecs use IP-only GOPs and a short keyframe interval.
        if (hevc) {
            attr.stRcAttr.stH265Cbr.u32Gop = (fps + 1) / 2;
            attr.stRcAttr.stH265Cbr.u32BitRate = bitrate / 1000;
            attr.stRcAttr.stH265Cbr.u32SrcFrameRateNum = fps;
            attr.stRcAttr.stH265Cbr.u32SrcFrameRateDen = 1;
            attr.stRcAttr.stH265Cbr.fr32DstFrameRateNum = fps;
            attr.stRcAttr.stH265Cbr.fr32DstFrameRateDen = 1;
        } else {
            attr.stRcAttr.stH264Cbr.u32Gop = (fps + 1) / 2;
            attr.stRcAttr.stH264Cbr.u32BitRate = bitrate / 1000;
            attr.stRcAttr.stH264Cbr.u32SrcFrameRateNum = fps;
            attr.stRcAttr.stH264Cbr.u32SrcFrameRateDen = 1;
            attr.stRcAttr.stH264Cbr.fr32DstFrameRateNum = fps;
            attr.stRcAttr.stH264Cbr.fr32DstFrameRateDen = 1;
        }
        const RK_S32 result = create_venc_channel(&channel, attr);
        if (result != RK_SUCCESS) {
            channel = -1;
            AICO_LOG_ERROR("video", "encoder_create_failed", "codec=%s status=%#x", codec.c_str(), result);
            return false;
        }
        if (hevc) {
            VENC_H265_VUI_S vui{};
            if (RK_MPI_VENC_GetH265Vui(channel, &vui) != RK_SUCCESS) return false;
            vui.stVuiTimeInfo.timing_info_present_flag = 1;
            vui.stVuiTimeInfo.num_units_in_tick = 1;
            vui.stVuiTimeInfo.time_scale = fps;
            if (RK_MPI_VENC_SetH265Vui(channel, &vui) != RK_SUCCESS) return false;
        } else {
            VENC_H264_VUI_S vui{};
            if (RK_MPI_VENC_GetH264Vui(channel, &vui) != RK_SUCCESS) return false;
            vui.stVuiTimeInfo.timing_info_present_flag = 1;
            vui.stVuiTimeInfo.fixed_frame_rate_flag = 0;
            vui.stVuiTimeInfo.num_units_in_tick = 1;
            vui.stVuiTimeInfo.time_scale = fps * 2;
            if (RK_MPI_VENC_SetH264Vui(channel, &vui) != RK_SUCCESS) return false;
        }
        VENC_RECV_PIC_PARAM_S receive{};
        receive.s32RecvPicNum = -1;
        if (RK_MPI_VENC_StartRecvFrame(channel, &receive) != RK_SUCCESS) return false;
        width = metadata.width;
        height = metadata.height;
        AICO_LOG_INFO("video", "encoder_ready", "codec=%s channel=%d width=%u height=%u fps=%u bitrate=%u", codec.c_str(), channel, width, height, fps, bitrate);
        return true;
    }
};

FrameVideoEncoder::FrameVideoEncoder() {}
FrameVideoEncoder::~FrameVideoEncoder() {}

bool FrameVideoEncoder::encode(const std::shared_ptr<const FrameImage>& image,
                               const FrameMetadata& metadata, const std::string& codec, uint32_t fps,
                               uint32_t bitrate, std::vector<uint8_t>* output) {
    FrameDmaView dma;
    if ((codec != "h264" && codec != "h265") || !image || !output || metadata.pixel_format != "nv12" ||
        !image->dma_view(&dma) || !dma.handle || metadata.width == 0 || metadata.height == 0 ||
        metadata.width > 4096 || metadata.height > 4096 ||
        ((metadata.width | metadata.height) & 1U)) return false;
    if (!state_ || state_->width != metadata.width || state_->height != metadata.height || state_->codec != codec) {
        state_.reset();
        state_.reset(new State());
        if (!state_->open(metadata, dma, codec, fps, bitrate)) {
            state_.reset();
            return false;
        }
    }
    VIDEO_FRAME_INFO_S frame{};
    frame.stVFrame.pMbBlk = dma.handle;
    frame.stVFrame.u32Width = metadata.width;
    frame.stVFrame.u32Height = metadata.height;
    frame.stVFrame.u32VirWidth = dma.virtual_width;
    frame.stVFrame.u32VirHeight = dma.virtual_height;
    frame.stVFrame.enPixelFormat = RK_FMT_YUV420SP;
    frame.stVFrame.enCompressMode = COMPRESS_MODE_NONE;
    frame.stVFrame.u64PTS = metadata.capture_ts_ns / 1000;
    RK_S32 result = RK_MPI_VENC_SendFrame(state_->channel, &frame, 1000);
    if (result != RK_SUCCESS) {
        AICO_LOG_ERROR("video", "encoder_send_failed", "codec=%s status=%#x", codec.c_str(), result);
        return false;
    }
    VENC_PACK_S packs[16]{};
    VENC_STREAM_S stream{};
    stream.pstPack = packs;
    stream.u32PackCount = 16;
    result = RK_MPI_VENC_GetStream(state_->channel, &stream, 1000);
    if (result != RK_SUCCESS) {
        AICO_LOG_ERROR("video", "encoder_get_failed", "codec=%s status=%#x", codec.c_str(), result);
        return false;
    }
    output->clear();
    bool valid = stream.u32PackCount > 0 && stream.u32PackCount <= 16;
    for (uint32_t index = 0; valid && index < stream.u32PackCount; ++index) {
        const VENC_PACK_S& pack = packs[index];
        const uint8_t* data = static_cast<const uint8_t*>(RK_MPI_MB_Handle2VirAddr(pack.pMbBlk));
        const uint64_t capacity = RK_MPI_MB_GetSize(pack.pMbBlk);
        valid = data && pack.u32Len > 0 && pack.u32Len <= 8 * 1024 * 1024 &&
                (capacity == 0 || pack.u32Len <= capacity) &&
                output->size() + pack.u32Len <= 8 * 1024 * 1024;
        // Rockit returns an MB handle already adjusted to the packet offset.
        if (valid) output->insert(output->end(), data, data + pack.u32Len);
    }
    const RK_S32 released = RK_MPI_VENC_ReleaseStream(state_->channel, &stream);
    return valid && released == RK_SUCCESS && !output->empty();
}
}  // namespace aico
