#pragma once

#include "vad_common.h"

namespace aico_vad {

class SileroCPUVAD {
public:
    bool init(const std::string& weights_path, std::string* err) {
        if (!weights_.load(weights_path, true, err)) {
            return false;
        }
        if (!encoder_.init(&weights_, err)) {
            return false;
        }
        if (!decoder_.init(&weights_.recurrent, err)) {
            return false;
        }
        reset();
        return true;
    }

    void reset() {
        feature_extractor_.reset();
        decoder_.reset();
    }

    bool infer(const int16_t* pcm, float* probability, std::string* err) {
        feature_extractor_.compute(pcm, features_);
        if (!encoder_.run(features_, encoder_out_, err)) {
            return false;
        }
        *probability = decoder_.infer(encoder_out_);
        feature_extractor_.update_context(pcm);
        return true;
    }

private:
    SileroWeights weights_;
    STFTFeatureExtractor feature_extractor_;
    SileroConvEncoder encoder_;
    SileroLSTMDecoder decoder_;
    float features_[kSTFTBins * kFeatureFrames];
    float encoder_out_[kHidden];
};

}  // namespace aico_vad
