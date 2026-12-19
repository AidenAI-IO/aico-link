#include "grounding_jpeg.h"

#define STBI_ONLY_JPEG
#define STBI_NO_STDIO
#define STBI_MAX_DIMENSIONS 2048
#if defined(__ARM_NEON)
#define STBI_NEON
#endif
#define STB_IMAGE_IMPLEMENTATION
#include "stb_image.h"

uint8_t *decode_grounding_jpeg(const uint8_t *data, size_t size, uint32_t width, uint32_t height) {
    if (!data || !size || size > GROUNDING_MAX_JPEG || !width || !height ||
        width > 2048 || height > 2048 || width * height > 1920u * 1080u) return NULL;
    int w, h, channels;
    if (!stbi_info_from_memory(data, (int)size, &w, &h, &channels) ||
        w != (int)width || h != (int)height) return NULL;
    uint8_t *rgb = stbi_load_from_memory(data, (int)size, &w, &h, &channels, 3);
    if (w != (int)width || h != (int)height) {
        stbi_image_free(rgb);
        return NULL;
    }
    return rgb;
}
