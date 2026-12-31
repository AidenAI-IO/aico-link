#pragma once

#include <cmath>
#include <cstdint>

namespace aico_vad {

// One periodic Hann window, unnormalized forward FFT, frequency-major output.
// The four overlapping windows reuse the same small tables on every VAD frame.
class SileroSpectrum {
public:
    static constexpr int size = 256;
    static constexpr int bins = size / 2 + 1;

    SileroSpectrum() {
        const double step = 2.0 * 3.14159265358979323846 / size;
        for (int i = 0; i < size; ++i) {
            window_[i] = static_cast<float>(0.5 - 0.5 * std::cos(step * i));
            // Bit-reversed input lets the butterflies produce bins in order.
            reverse_[i] = static_cast<uint8_t>((reverse_[i / 2] >> 1) | ((i & 1) << 7));
        }
        for (int i = 0; i < size / 2; ++i) {
            cosine_[i] = static_cast<float>(std::cos(step * i));
            sine_[i] = static_cast<float>(-std::sin(step * i));
        }
    }

    void magnitude(const float* samples, float* output, int stride) const {
        float real[size], imag[size] = {};
        for (int i = 0; i < size; ++i) {
            real[reverse_[i]] = samples[i] * window_[i];
        }
        for (int half = 1; half < size; half *= 2) {
            const int step = size / (2 * half);
            for (int base = 0; base < size; base += 2 * half) {
                for (int j = 0; j < half; ++j) {
                    const int a = base + j, b = a + half;
                    const float c = cosine_[j * step], s = sine_[j * step];
                    const float re = real[b] * c - imag[b] * s;
                    const float im = real[b] * s + imag[b] * c;
                    real[b] = real[a] - re;
                    imag[b] = imag[a] - im;
                    real[a] += re;
                    imag[a] += im;
                }
            }
        }
        for (int i = 0; i < bins; ++i) {
            output[i * stride] = std::sqrt(real[i] * real[i] + imag[i] * imag[i]);
        }
    }

private:
    uint8_t reverse_[size] = {};
    float window_[size], cosine_[size / 2], sine_[size / 2];
};

}  // namespace aico_vad
