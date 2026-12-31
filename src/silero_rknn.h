#pragma once

#include "aico_log.h"
#if defined(AICO_RKNN_FULL_RUNTIME)
#include <rknn_api.h>
#else
#include "rknn_api_minimal.h"
#endif
#include "vad_common.h"

#include <memory>

namespace aico_vad {

inline const char* tensor_type_name(rknn_tensor_type type) {
    switch (type) {
    case RKNN_TENSOR_FLOAT32: return "FP32";
    case RKNN_TENSOR_FLOAT16: return "FP16";
    case RKNN_TENSOR_INT8: return "INT8";
    case RKNN_TENSOR_UINT8: return "UINT8";
    case RKNN_TENSOR_INT16: return "INT16";
    case RKNN_TENSOR_UINT16: return "UINT16";
    case RKNN_TENSOR_INT32: return "INT32";
    case RKNN_TENSOR_UINT32: return "UINT32";
    case RKNN_TENSOR_INT64: return "INT64";
    case RKNN_TENSOR_BOOL: return "BOOL";
    case RKNN_TENSOR_INT4: return "INT4";
    case RKNN_TENSOR_BFLOAT16: return "BF16";
    default: return "UNKNOWN";
    }
}

inline uint32_t tensor_type_bytes(rknn_tensor_type type) {
    switch (type) {
    case RKNN_TENSOR_FLOAT32:
    case RKNN_TENSOR_INT32:
    case RKNN_TENSOR_UINT32:
        return 4;
    case RKNN_TENSOR_FLOAT16:
    case RKNN_TENSOR_BFLOAT16:
    case RKNN_TENSOR_INT16:
    case RKNN_TENSOR_UINT16:
        return 2;
    case RKNN_TENSOR_INT8:
    case RKNN_TENSOR_UINT8:
    case RKNN_TENSOR_BOOL:
        return 1;
    case RKNN_TENSOR_INT64:
        return 8;
    default:
        return 0;
    }
}

inline uint32_t tensor_storage_bytes(const rknn_tensor_attr& attr) {
    if (attr.size_with_stride > 0) {
        return attr.size_with_stride;
    }
    if (attr.size > 0) {
        return attr.size;
    }
    const uint32_t bytes_per_elem = tensor_type_bytes(attr.type);
    return bytes_per_elem == 0 ? 0 : attr.n_elems * bytes_per_elem;
}

// RKNN convolution encoder with the same CPU STFT and LSTM as SileroCPUVAD.
class SplitSileroVAD {
public:
    bool init(const std::string& encoder_path, const std::string& weights_path, std::string* err) {
        encoder_path_ = encoder_path;
        if (!weights_.load(weights_path, false, err)) return false;
        if (!decoder_.init(&weights_.recurrent, err)) return false;
        reset_cpu_state();
        return init_encoder(err);
    }

    // Only the standalone benchmark uses a CPU-only reset to time a warmed
    // encoder. Stream resets must go through reset_stream().
    void reset_for_benchmark() {
        reset_cpu_state();
    }

    bool reset_stream(std::string* err) {
        // A soft reset after inference can wedge the next rknn_run. Release
        // the encoder (including its I/O buffers) before rebuilding it.
        if (encoder_ && !encoder_used_) return true;
        const auto start = std::chrono::steady_clock::now();
        reset_cpu_state();
        encoder_.reset();
        if (!init_encoder(err)) return false;
        AICO_LOG_INFO("protocol", "encoder_reinit_ok",
                      "ctx=%llu reinit_ms=%.3f", static_cast<unsigned long long>(encoder_->ctx),
                      elapsed_ms(start, std::chrono::steady_clock::now()));
        return true;
    }

    void set_profile_stages(bool enabled) {
        profile_stages_ = enabled;
    }

    void reset_stage_totals() {
        stage_totals_ = StageTotals{};
    }

    void print_stage_totals(const std::string& label, int frames) const {
        if (!profile_stages_ || stage_totals_.frames == 0) {
            return;
        }
        const double denom = static_cast<double>(stage_totals_.frames);
        std::cout << std::fixed << std::setprecision(3)
                  << "STAGES backend=" << label
                  << " frames=" << frames
                  << " measured_frames=" << stage_totals_.frames
                  << " stft_ms=" << stage_totals_.stft_ms
                  << " quant_ms=" << stage_totals_.quant_ms
                  << " rknn_ms=" << stage_totals_.rknn_ms
                  << " dequant_ms=" << stage_totals_.dequant_ms
                  << " decoder_ms=" << stage_totals_.decoder_ms
                  << " context_ms=" << stage_totals_.context_ms
                  << " avg_stft_ms=" << (stage_totals_.stft_ms / denom)
                  << " avg_quant_ms=" << (stage_totals_.quant_ms / denom)
                  << " avg_rknn_ms=" << (stage_totals_.rknn_ms / denom)
                  << " avg_dequant_ms=" << (stage_totals_.dequant_ms / denom)
                  << " avg_decoder_ms=" << (stage_totals_.decoder_ms / denom)
                  << " avg_context_ms=" << (stage_totals_.context_ms / denom)
                  << std::endl;
    }

    bool infer(const int16_t* pcm, float* probability, std::string* err) {
        if (!encoder_) {
            *err = "encoder not initialized";
            return false;
        }
        StageTotals* totals = profile_stages_ ? &stage_totals_ : nullptr;
        std::chrono::steady_clock::time_point start;
        if (totals) start = std::chrono::steady_clock::now();
        feature_extractor_.compute(pcm, features_);
        if (totals) {
            const auto now = std::chrono::steady_clock::now();
            totals->stft_ms += elapsed_ms(start, now);
        }
        if (!run_encoder(err, totals)) return false;
        if (totals) start = std::chrono::steady_clock::now();
        *probability = decoder_.infer(encoder_out_);
        if (totals) {
            const auto now = std::chrono::steady_clock::now();
            totals->decoder_ms += elapsed_ms(start, now);
            start = now;
        }
        feature_extractor_.update_context(pcm);
        if (totals) {
            const auto now = std::chrono::steady_clock::now();
            totals->context_ms += elapsed_ms(start, now);
            totals->frames++;
        }
        return true;
    }

private:
    struct StageTotals {
        double stft_ms = 0.0;
        double quant_ms = 0.0;
        double rknn_ms = 0.0;
        double dequant_ms = 0.0;
        double decoder_ms = 0.0;
        double context_ms = 0.0;
        int frames = 0;
    };

    struct Encoder {
        rknn_context ctx = 0;
        rknn_tensor_attr input_attr{};
        rknn_tensor_attr output_attr{};
        rknn_tensor_mem* input_mem = nullptr;
        rknn_tensor_mem* output_mem = nullptr;

        ~Encoder() {
            if (!ctx) return;
            if (input_mem) rknn_destroy_mem(ctx, input_mem);
            if (output_mem) rknn_destroy_mem(ctx, output_mem);
            rknn_destroy(ctx);
        }
    };

    void reset_cpu_state() {
        feature_extractor_.reset();
        decoder_.reset();
    }

    static double elapsed_ms(std::chrono::steady_clock::time_point start,
                             std::chrono::steady_clock::time_point end) {
        return std::chrono::duration<double, std::milli>(end - start).count();
    }

    static bool bind_tensor(Encoder& encoder, rknn_query_cmd query, uint32_t min_bytes,
                            rknn_tensor_attr& attr, rknn_tensor_mem*& mem,
                            bool input, std::string* err) {
        const char* name = input ? "input" : "output";
        int ret = rknn_query(encoder.ctx, query, &attr, sizeof(attr));
        if (ret != RKNN_SUCC) {
            *err = std::string("encoder query ") + name + " failed: " + std::to_string(ret);
            return false;
        }
        AICO_LOG_DEBUG("split_encoder", input ? "input_tensor_discovered" : "output_tensor_discovered",
                       "elements=%u type=%s scale=%g zero_point=%d", attr.n_elems,
                       tensor_type_name(attr.type), attr.scale, attr.zp);
        const uint32_t bytes = tensor_storage_bytes(attr);
        if (attr.type != RKNN_TENSOR_INT8 || attr.n_elems < min_bytes || bytes < min_bytes ||
            !(attr.scale > 0.0f) || !std::isfinite(attr.scale)) {
            *err = std::string("invalid split encoder ") + name + " tensor";
            return false;
        }
        if (input) attr.pass_through = 1;
        mem = rknn_create_mem(encoder.ctx, bytes);
        if (!mem || !mem->virt_addr || mem->size < bytes) {
            *err = std::string("encoder ") + name + " mem alloc failed";
            return false;
        }
        ret = rknn_set_io_mem(encoder.ctx, mem, &attr);
        if (ret != RKNN_SUCC) {
            *err = std::string("encoder set ") + name + " mem failed: " + std::to_string(ret);
            return false;
        }
        return true;
    }

    bool init_encoder(std::string* err) {
        if (encoder_path_.empty()) {
            *err = "encoder model path is empty";
            return false;
        }
        std::unique_ptr<Encoder> encoder(new Encoder);
        int ret = rknn_init(&encoder->ctx, const_cast<char*>(encoder_path_.c_str()), 0, 0, nullptr);
        if (ret != RKNN_SUCC) {
            encoder->ctx = 0;
            *err = "encoder rknn_init failed: " + std::to_string(ret);
            return false;
        }
        rknn_input_output_num io_num{};
        ret = rknn_query(encoder->ctx, RKNN_QUERY_IN_OUT_NUM, &io_num, sizeof(io_num));
        if (ret != RKNN_SUCC) {
            *err = "encoder query I/O count failed: " + std::to_string(ret);
            return false;
        }
        if (io_num.n_input != 1 || io_num.n_output != 1) {
            *err = "split encoder model must have exactly 1 input and 1 output";
            return false;
        }
        if (!bind_tensor(*encoder, RKNN_QUERY_NATIVE_INPUT_ATTR, kSTFTBins * kFeatureFrames,
                         encoder->input_attr, encoder->input_mem, true, err) ||
            !bind_tensor(*encoder, RKNN_QUERY_OUTPUT_ATTR, kHidden,
                         encoder->output_attr, encoder->output_mem, false, err)) {
            return false;
        }
        encoder_.swap(encoder);
        encoder_used_ = false;
        return true;
    }

    bool run_encoder(std::string* err, StageTotals* totals) {
        const auto& encoder = *encoder_;
        std::chrono::steady_clock::time_point start;
        if (totals) start = std::chrono::steady_clock::now();
        auto* dst = static_cast<uint8_t*>(encoder.input_mem->virt_addr);
        for (int i = 0; i < kSTFTBins * kFeatureFrames; ++i) {
            const float q = std::nearbyint(features_[i] / encoder.input_attr.scale + encoder.input_attr.zp);
            dst[i] = static_cast<uint8_t>(static_cast<int8_t>(std::max(-128.0f, std::min(127.0f, q))));
        }
        if (totals) {
            const auto now = std::chrono::steady_clock::now();
            totals->quant_ms += elapsed_ms(start, now);
            start = now;
        }
        encoder_used_ = true;  // Reinit on reset even if rknn_run fails.
        const int ret = rknn_run(encoder.ctx, nullptr);
        if (ret != RKNN_SUCC) {
            *err = "encoder rknn_run failed: " + std::to_string(ret);
            return false;
        }
        if (totals) {
            const auto now = std::chrono::steady_clock::now();
            totals->rknn_ms += elapsed_ms(start, now);
            start = now;
        }
        const auto* src = static_cast<const int8_t*>(encoder.output_mem->virt_addr);
        for (int i = 0; i < kHidden; ++i) {
            encoder_out_[i] = (static_cast<float>(src[i]) - encoder.output_attr.zp) * encoder.output_attr.scale;
        }
        if (totals) {
            totals->dequant_ms += elapsed_ms(start, std::chrono::steady_clock::now());
        }
        return true;
    }

    std::string encoder_path_;
    std::unique_ptr<Encoder> encoder_;
    bool encoder_used_ = false;
    SileroWeights weights_;
    STFTFeatureExtractor feature_extractor_;
    SileroLSTMDecoder decoder_;
    float features_[kSTFTBins * kFeatureFrames];
    float encoder_out_[kHidden];
    bool profile_stages_ = false;
    StageTotals stage_totals_;
};

}  // namespace aico_vad
