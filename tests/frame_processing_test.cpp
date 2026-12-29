#include "doctest.h"
#include "frame_processing.h"
#include <algorithm>
#include <cstdint>
#include <cstring>
#include <vector>

using aico::FrameMetadata;
using aico::convert_frame_to_rgb;
using aico::crop_frame_black_bars;
using aico::crop_frame_center;
using aico::crop_frame_center_aspect_auto;
using aico::crop_frame_horizontal_center;
using aico::crop_frame_horizontal_black_bars;
using aico::encode_frame_to_bmp;
using aico::encode_frame_to_png;
using aico::encode_rgb_to_png;
using aico::encode_rgb_to_bmp;
using aico::resolve_frame_black_bars_crop;
using aico::resolve_frame_center_aspect_auto_crop;
using aico::resolve_frame_center_crop;
using aico::scale_rgb_nearest;

namespace {

uint32_t le32_at(const std::vector<uint8_t>& bytes, size_t off) {
    return static_cast<uint32_t>(bytes[off]) |
           (static_cast<uint32_t>(bytes[off + 1]) << 8) |
           (static_cast<uint32_t>(bytes[off + 2]) << 16) |
           (static_cast<uint32_t>(bytes[off + 3]) << 24);
}

TEST_CASE("progress features sample the cropped NV12 planes before marking") {
    const unsigned stride = 224, height = 416;
    std::vector<uint8_t> image(stride*height*3/2, 0);
    auto* uv = image.data() + stride*height;
    aico::FrameNV12View view{image.data(), uv, 208, 404, stride};
    FrameMetadata jpeg{};
    jpeg.width = 200;
    jpeg.height = 400;
    jpeg.crop_x = 4;
    jpeg.crop_y = 2;
    REQUIRE(aico::crop_nv12_view(&view, jpeg));
    image[34*stride+4] = 101;
    image[34*stride+5] = 250; // skipped
    uv[17*stride+4] = 42;
    uv[17*stride+5] = 93;
    image[2*stride+11] = 155; // top edge of the clipped ring, dx=7
    std::vector<uint8_t> features;
    aico::sample_progress(view, 0, 0, &features);
    REQUIRE(features.size() == 40*80*12 + 11*11 - 7*7);
    CHECK(le32_at(features, 0) == 101);
    CHECK(le32_at(features, 4) == 42);
    CHECK(le32_at(features, 8) == 93);
    CHECK(features[40*80*12] == 155);
    std::vector<uint8_t> canvas;
    aico::copy_nv12_view(view, &canvas);
    REQUIRE(canvas.size() == 200*400*3/2);
    CHECK(canvas[32*200] == 101);
    CHECK(canvas[200*400+16*200] == 42);
}

uint32_t be32_at(const std::vector<uint8_t>& bytes, size_t off) {
    return (static_cast<uint32_t>(bytes[off]) << 24) |
           (static_cast<uint32_t>(bytes[off + 1]) << 16) |
           (static_cast<uint32_t>(bytes[off + 2]) << 8) |
           static_cast<uint32_t>(bytes[off + 3]);
}

FrameMetadata frame_meta(uint32_t width, uint32_t height, const char* format) {
    FrameMetadata metadata;
    metadata.width = width;
    metadata.height = height;
    metadata.pixel_format = format;
    metadata.stride = width * 2;
    metadata.bytes = metadata.stride * height;
    return metadata;
}

std::vector<uint8_t> uyvy_from_luma(uint32_t width, uint32_t height,
                                    const std::vector<uint8_t>& luma) {
    std::vector<uint8_t> uyvy;
    uyvy.reserve(static_cast<size_t>(width) * height * 2U);
    for (uint32_t y = 0; y < height; ++y) {
        for (uint32_t x = 0; x < width; x += 2) {
            uyvy.push_back(128);
            uyvy.push_back(luma[static_cast<size_t>(y) * width + x]);
            uyvy.push_back(128);
            uyvy.push_back(luma[static_cast<size_t>(y) * width + x + 1]);
        }
    }
    return uyvy;
}

void check_crop_metadata_matches(const FrameMetadata& resolved,
                                 const FrameMetadata& materialized) {
    CHECK(resolved.width == materialized.width);
    CHECK(resolved.height == materialized.height);
    CHECK(resolved.source_width == materialized.source_width);
    CHECK(resolved.source_height == materialized.source_height);
    CHECK(resolved.crop_x == materialized.crop_x);
    CHECK(resolved.crop_y == materialized.crop_y);
    CHECK(resolved.crop_width == materialized.crop_width);
    CHECK(resolved.crop_height == materialized.crop_height);
    CHECK(resolved.pixel_format == materialized.pixel_format);
    CHECK(resolved.stride == materialized.stride);
    CHECK(resolved.bytes == materialized.bytes);
    REQUIRE(resolved.planes.size() == materialized.planes.size());
    for (size_t i = 0; i < resolved.planes.size(); ++i) {
        CHECK(resolved.planes[i].offset == materialized.planes[i].offset);
        CHECK(resolved.planes[i].stride == materialized.planes[i].stride);
        CHECK(resolved.planes[i].bytes == materialized.planes[i].bytes);
    }
}

}

TEST_CASE("convert_frame_to_rgb converts UYVY packed pixels") {
    FrameMetadata metadata = frame_meta(2, 1, "uyvy");
    std::vector<uint8_t> uyvy = {128, 235, 128, 16};
    std::vector<uint8_t> rgb;

    REQUIRE(convert_frame_to_rgb(metadata, uyvy, &rgb));
    REQUIRE(rgb.size() == 6);
    CHECK(rgb[0] == 255);
    CHECK(rgb[1] == 255);
    CHECK(rgb[2] == 255);
    CHECK(rgb[3] == 0);
    CHECK(rgb[4] == 0);
    CHECK(rgb[5] == 0);
}

TEST_CASE("crop raw UYVY frame removes only horizontal black pixel pairs") {
    FrameMetadata metadata = frame_meta(8, 1, "uyvy");
    std::vector<uint8_t> uyvy = {
        128, 16, 128, 16,
        128, 235, 128, 235,
        128, 235, 128, 235,
        128, 16, 128, 16,
    };
    FrameMetadata cropped_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(crop_frame_horizontal_black_bars(metadata, uyvy, 0, &cropped_metadata, &cropped));
    CHECK(cropped_metadata.width == 4);
    CHECK(cropped_metadata.height == 1);
    CHECK(cropped_metadata.source_width == 8);
    CHECK(cropped_metadata.crop_x == 2);
    CHECK(cropped_metadata.crop_width == 4);
    CHECK(cropped_metadata.stride == 8);
    CHECK(cropped_metadata.bytes == 8);
    CHECK(cropped == std::vector<uint8_t>{128, 235, 128, 235, 128, 235, 128, 235});
}

TEST_CASE("crop raw UYVY frame keeps an all-black frame intact") {
    FrameMetadata metadata = frame_meta(8, 1, "uyvy");
    std::vector<uint8_t> uyvy(16, 128);
    FrameMetadata cropped_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(crop_frame_horizontal_black_bars(metadata, uyvy, 0,
                                              &cropped_metadata, &cropped));
    CHECK(cropped_metadata.width == 8);
    CHECK(cropped_metadata.crop_x == 0);
    CHECK(cropped_metadata.crop_width == 8);
    CHECK(cropped == uyvy);
}

TEST_CASE("crop raw UYVY frame honors centered minimal width") {
    FrameMetadata metadata = frame_meta(8, 1, "uyvy");
    std::vector<uint8_t> uyvy = {
        128, 16, 128, 16,
        128, 235, 128, 235,
        128, 16, 128, 16,
        128, 16, 128, 16,
    };
    FrameMetadata cropped_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(crop_frame_horizontal_black_bars(metadata, uyvy, 4, &cropped_metadata, &cropped));
    CHECK(cropped_metadata.crop_x == 2);
    CHECK(cropped_metadata.crop_width == 4);
    CHECK(cropped.size() == 8);
}

TEST_CASE("crop raw UYVY frame uses centered width without scanning") {
    FrameMetadata metadata = frame_meta(10, 2, "uyvy");
    std::vector<uint8_t> uyvy(40);
    for (size_t i = 0; i < uyvy.size(); ++i) {
        uyvy[i] = static_cast<uint8_t>(i);
    }
    FrameMetadata cropped_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(crop_frame_horizontal_center(metadata, uyvy, 5,
                                          &cropped_metadata, &cropped));
    CHECK(cropped_metadata.width == 6);
    CHECK(cropped_metadata.height == 2);
    CHECK(cropped_metadata.source_width == 10);
    CHECK(cropped_metadata.source_height == 2);
    CHECK(cropped_metadata.crop_x == 2);
    CHECK(cropped_metadata.crop_width == 6);
    CHECK(cropped_metadata.crop_height == 2);
    CHECK(cropped_metadata.stride == 12);
    CHECK(cropped_metadata.bytes == 24);
    CHECK(cropped == std::vector<uint8_t>{
        4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15,
        24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35,
    });
}

TEST_CASE("crop raw UYVY frame uses centered height without scanning") {
    FrameMetadata metadata = frame_meta(4, 6, "uyvy");
    std::vector<uint8_t> uyvy(48);
    for (size_t i = 0; i < uyvy.size(); ++i) {
        uyvy[i] = static_cast<uint8_t>(i);
    }
    FrameMetadata cropped_metadata;
    FrameMetadata resolved_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(resolve_frame_center_crop(metadata, uyvy, 4, 2, &resolved_metadata));
    REQUIRE(crop_frame_center(metadata, uyvy, 4, 2,
                              &cropped_metadata, &cropped));
    check_crop_metadata_matches(resolved_metadata, cropped_metadata);
    CHECK(cropped_metadata.width == 4);
    CHECK(cropped_metadata.height == 2);
    CHECK(cropped_metadata.source_width == 4);
    CHECK(cropped_metadata.source_height == 6);
    CHECK(cropped_metadata.crop_x == 0);
    CHECK(cropped_metadata.crop_y == 2);
    CHECK(cropped_metadata.crop_width == 4);
    CHECK(cropped_metadata.crop_height == 2);
    CHECK(cropped_metadata.bytes == 16);
    CHECK(cropped == std::vector<uint8_t>{
        16, 17, 18, 19, 20, 21, 22, 23,
        24, 25, 26, 27, 28, 29, 30, 31,
    });
}

TEST_CASE("crop raw UYVY frame detects top and bottom black bars") {
    FrameMetadata metadata = frame_meta(4, 6, "uyvy");
    std::vector<uint8_t> uyvy;
    for (int y = 0; y < 6; ++y) {
        const uint8_t luma = y >= 2 && y <= 3 ? 235 : 16;
        for (int x = 0; x < 2; ++x) {
            uyvy.push_back(128);
            uyvy.push_back(luma);
            uyvy.push_back(128);
            uyvy.push_back(luma);
        }
    }
    FrameMetadata cropped_metadata;
    FrameMetadata resolved_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(resolve_frame_black_bars_crop(metadata, uyvy, &resolved_metadata));
    REQUIRE(crop_frame_black_bars(metadata, uyvy, &cropped_metadata, &cropped));
    check_crop_metadata_matches(resolved_metadata, cropped_metadata);
    CHECK(cropped_metadata.width == 4);
    CHECK(cropped_metadata.height == 2);
    CHECK(cropped_metadata.crop_x == 0);
    CHECK(cropped_metadata.crop_y == 2);
    CHECK(cropped_metadata.crop_width == 4);
    CHECK(cropped_metadata.crop_height == 2);
    CHECK(cropped.size() == 16);
}

TEST_CASE("known screen ratio derives landscape orientation from current frame") {
    FrameMetadata metadata = frame_meta(12, 8, "uyvy");
    std::vector<uint8_t> luma(96, 16);
    for (uint32_t y = 1; y < 7; ++y) {
        for (uint32_t x = 0; x < 12; ++x) {
            luma[static_cast<size_t>(y) * 12 + x] =
                static_cast<uint8_t>((x + y) % 2 == 0 ? 35 : 20);
        }
    }
    const std::vector<uint8_t> uyvy = uyvy_from_luma(12, 8, luma);
    FrameMetadata cropped_metadata;
    FrameMetadata resolved_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(resolve_frame_center_aspect_auto_crop(metadata, uyvy, 2, 4,
                                                  &resolved_metadata));
    REQUIRE(crop_frame_center_aspect_auto(metadata, uyvy, 2, 4,
                                          &cropped_metadata, &cropped));
    check_crop_metadata_matches(resolved_metadata, cropped_metadata);
    CHECK(cropped_metadata.width == 12);
    CHECK(cropped_metadata.height == 6);
    CHECK(cropped_metadata.crop_x == 0);
    CHECK(cropped_metadata.crop_y == 1);
}

TEST_CASE("known screen ratio retains one row to make landscape crop even") {
    FrameMetadata metadata = frame_meta(16, 12, "uyvy");
    std::vector<uint8_t> luma(192, 16);
    for (uint32_t y = 1; y < 11; ++y) {
        for (uint32_t x = 0; x < 16; ++x) {
            luma[static_cast<size_t>(y) * 16 + x] =
                static_cast<uint8_t>((x + y) % 2 == 0 ? 235 : 180);
        }
    }
    const std::vector<uint8_t> uyvy = uyvy_from_luma(16, 12, luma);
    FrameMetadata cropped_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(crop_frame_center_aspect_auto(metadata, uyvy, 4, 7,
                                          &cropped_metadata, &cropped));
    CHECK(cropped_metadata.width == 16);
    CHECK(cropped_metadata.height == 10);
    CHECK(cropped_metadata.crop_x == 0);
    CHECK(cropped_metadata.crop_y == 1);
}

TEST_CASE("known screen ratio derives portrait orientation from current frame") {
    FrameMetadata metadata = frame_meta(12, 8, "uyvy");
    std::vector<uint8_t> luma(96, 16);
    for (uint32_t y = 0; y < 8; ++y) {
        for (uint32_t x = 4; x < 8; ++x) {
            luma[static_cast<size_t>(y) * 12 + x] =
                static_cast<uint8_t>((x + y) % 2 == 0 ? 235 : 180);
        }
    }
    const std::vector<uint8_t> uyvy = uyvy_from_luma(12, 8, luma);
    FrameMetadata cropped_metadata;
    FrameMetadata resolved_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(resolve_frame_center_aspect_auto_crop(metadata, uyvy, 4, 2,
                                                  &resolved_metadata));
    REQUIRE(crop_frame_center_aspect_auto(metadata, uyvy, 4, 2,
                                          &cropped_metadata, &cropped));
    check_crop_metadata_matches(resolved_metadata, cropped_metadata);
    CHECK(cropped_metadata.width == 4);
    CHECK(cropped_metadata.height == 8);
    CHECK(cropped_metadata.crop_x == 4);
    CHECK(cropped_metadata.crop_y == 0);
}

// A dark screen in a frame the size the board captures. Each whole frame
// line averages out as black, so the sampled border score ties between the
// two orientations; only the phone's own region tells them apart.
static std::vector<uint8_t> dark_frame_nv12(uint32_t width, uint32_t height) {
    std::vector<uint8_t> nv12(static_cast<size_t>(width) * height * 3U / 2U, 128);
    std::fill(nv12.begin(), nv12.begin() + static_cast<size_t>(width) * height, 16);
    return nv12;
}

static FrameMetadata nv12_meta(uint32_t width, uint32_t height) {
    FrameMetadata metadata;
    metadata.width = width;
    metadata.height = height;
    metadata.pixel_format = "nv12";
    metadata.stride = width;
    metadata.bytes = static_cast<uint32_t>(static_cast<size_t>(width) * height * 3U / 2U);
    return metadata;
}

TEST_CASE("dark portrait screen keeps portrait when the sampled border score ties") {
    // A portrait 440x956 phone mirrored into 1920x1080 occupies the centered
    // columns 712..1207 on a dark UI. Its only bright content in the rows a
    // landscape crop removes (0..97) is status bar text on rows 28..55, which
    // the five sampled border rows (0, 24, 48, 72, 97) step over, the same
    // as a real dark sheet captured on the board.
    const uint32_t width = 1920;
    const uint32_t height = 1080;
    FrameMetadata metadata = nv12_meta(width, height);
    std::vector<uint8_t> frame = dark_frame_nv12(width, height);
    for (uint32_t y = 28; y < 56; ++y) {
        if (y == 48) {
            continue;
        }
        for (uint32_t x = 740; x < 1180; x += 3) {
            frame[static_cast<size_t>(y) * width + x] = 235;
        }
    }
    // Some dark UI content in the phone's middle rows.
    for (uint32_t y = 300; y < 340; ++y) {
        for (uint32_t x = 760; x < 1160; x += 4) {
            frame[static_cast<size_t>(y) * width + x] = 200;
        }
    }
    FrameMetadata resolved;

    REQUIRE(resolve_frame_center_aspect_auto_crop(metadata, frame, 440, 956, &resolved));
    CHECK(resolved.crop_y == 0);
    CHECK(resolved.crop_height == height);
    CHECK(resolved.crop_width < 520);
    aico::FrameLumaView view{frame.data(), width * height, width, 1};
    FrameMetadata dma;
    REQUIRE(aico::resolve_luma_crop(metadata, view, 440, 956, &dma));
    check_crop_metadata_matches(resolved, dma);
    --view.bytes;
    CHECK_FALSE(aico::resolve_luma_crop(metadata, view, 440, 956, &dma));
}

TEST_CASE("dark landscape screen keeps landscape when the sampled border score ties") {
    // The mirror case: a landscape phone spans the frame width between black
    // bars above and below, with bright text only near its left edge, which a
    // portrait crop would cut.
    const uint32_t width = 1920;
    const uint32_t height = 1080;
    FrameMetadata metadata = nv12_meta(width, height);
    std::vector<uint8_t> frame = dark_frame_nv12(width, height);
    // Landscape content sits in rows 98..981; its bright text lies in columns
    // that a portrait crop removes, between the five sampled border columns
    // (0, 177, 355, 533, 711), and in rows sparse enough to keep each whole
    // frame column black on average.
    for (uint32_t y = 150; y < 930; y += 6) {
        for (uint32_t x = 30; x < 170; ++x) {
            frame[static_cast<size_t>(y) * width + x] = 235;
        }
    }
    FrameMetadata resolved;

    REQUIRE(resolve_frame_center_aspect_auto_crop(metadata, frame, 440, 956, &resolved));
    CHECK(resolved.crop_x == 0);
    CHECK(resolved.crop_width == width);
    CHECK(resolved.crop_height < height);
}

TEST_CASE("dark portrait screen keeps short content when both crops cut something") {
    // A seven-row status bar inside the portrait columns, plus a small
    // bright patch outside them: both crops would remove some content, and
    // portrait removes far less.
    const uint32_t width = 1920;
    const uint32_t height = 1080;
    FrameMetadata metadata = nv12_meta(width, height);
    std::vector<uint8_t> frame = dark_frame_nv12(width, height);
    for (uint32_t y = 30; y < 37; ++y) {
        for (uint32_t x = 740; x < 1180; x += 3) {
            frame[static_cast<size_t>(y) * width + x] = 235;
        }
    }
    for (uint32_t y = 500; y < 520; ++y) {
        for (uint32_t x = 300; x < 308; ++x) {
            frame[static_cast<size_t>(y) * width + x] = 235;
        }
    }
    FrameMetadata resolved;

    REQUIRE(resolve_frame_center_aspect_auto_crop(metadata, frame, 440, 956, &resolved));
    CHECK(resolved.crop_y == 0);
    CHECK(resolved.crop_height == height);
    CHECK(resolved.crop_width < 520);
}

TEST_CASE("a stray bright pixel does not pick the orientation of a dark frame") {
    // One bright pixel in a row a landscape crop removes is noise, not a
    // portrait status bar: the orientation stays with the geometry fallback.
    const uint32_t width = 1920;
    const uint32_t height = 1080;
    FrameMetadata metadata = nv12_meta(width, height);
    std::vector<uint8_t> frame = dark_frame_nv12(width, height);
    frame[static_cast<size_t>(40) * width + 1000] = 235;
    FrameMetadata resolved;

    REQUIRE(resolve_frame_center_aspect_auto_crop(metadata, frame, 440, 956, &resolved));
    CHECK(resolved.crop_x == 0);
    CHECK(resolved.crop_width == width);
}

TEST_CASE("known screen ratio retains one column to make portrait crop even") {
    FrameMetadata metadata = frame_meta(16, 12, "uyvy");
    std::vector<uint8_t> luma(192, 16);
    for (uint32_t y = 0; y < 12; ++y) {
        for (uint32_t x = 4; x < 12; ++x) {
            luma[static_cast<size_t>(y) * 16 + x] =
                static_cast<uint8_t>((x + y) % 2 == 0 ? 235 : 180);
        }
    }
    const std::vector<uint8_t> uyvy = uyvy_from_luma(16, 12, luma);
    FrameMetadata cropped_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(crop_frame_center_aspect_auto(metadata, uyvy, 4, 7,
                                          &cropped_metadata, &cropped));
    CHECK(cropped_metadata.width == 8);
    CHECK(cropped_metadata.height == 12);
    CHECK(cropped_metadata.crop_x == 4);
    CHECK(cropped_metadata.crop_y == 0);
}

TEST_CASE("crop raw NV12 frame rebuilds plane metadata") {
    FrameMetadata metadata;
    metadata.width = 8;
    metadata.height = 2;
    metadata.pixel_format = "nv12";
    metadata.stride = 8;
    metadata.bytes = 24;
    std::vector<uint8_t> nv12 = {
        16, 16, 235, 235, 235, 235, 16, 16,
        16, 16, 235, 235, 235, 235, 16, 16,
        128, 128, 128, 128, 128, 128, 128, 128,
    };
    FrameMetadata cropped_metadata;
    std::vector<uint8_t> cropped;

    REQUIRE(crop_frame_horizontal_black_bars(metadata, nv12, 0, &cropped_metadata, &cropped));
    CHECK(cropped_metadata.width == 4);
    CHECK(cropped_metadata.crop_x == 2);
    CHECK(cropped_metadata.stride == 4);
    CHECK(cropped_metadata.bytes == 12);
    REQUIRE(cropped_metadata.planes.size() == 2);
    CHECK(cropped_metadata.planes[0].offset == 0);
    CHECK(cropped_metadata.planes[0].stride == 4);
    CHECK(cropped_metadata.planes[0].bytes == 8);
    CHECK(cropped_metadata.planes[1].offset == 8);
    CHECK(cropped_metadata.planes[1].stride == 4);
    CHECK(cropped_metadata.planes[1].bytes == 4);
    CHECK(cropped == std::vector<uint8_t>{
        235, 235, 235, 235,
        235, 235, 235, 235,
        128, 128, 128, 128,
    });
}

TEST_CASE("crop raw NV12 frame rejects odd height before conversion") {
    FrameMetadata metadata;
    metadata.width = 2;
    metadata.height = 3;
    metadata.pixel_format = "nv12";
    metadata.stride = 2;
    metadata.bytes = 9;
    std::vector<uint8_t> nv12(9, 128);
    FrameMetadata cropped_metadata;
    std::vector<uint8_t> cropped;

    CHECK_FALSE(crop_frame_horizontal_black_bars(metadata, nv12, 0, &cropped_metadata, &cropped));
}

TEST_CASE("crop raw NV12 frame preserves resolved chroma plane contents") {
    FrameMetadata metadata;
    metadata.width = 8;
    metadata.height = 4;
    metadata.pixel_format = "nv12";
    metadata.stride = 8;
    metadata.bytes = 48;
    std::vector<uint8_t> frame(48);
    for (size_t i = 0; i < 32; ++i) frame[i] = static_cast<uint8_t>(i);
    for (size_t row = 0; row < 2; ++row) {
        for (size_t x = 0; x < 8; ++x) {
            frame[32 + row * 8 + x] = static_cast<uint8_t>(10 + row * 10 + x);
        }
    }
    FrameMetadata resolved;
    FrameMetadata materialized;
    std::vector<uint8_t> cropped;
    REQUIRE(resolve_frame_center_crop(metadata, frame, 4, 2, &resolved));
    REQUIRE(crop_frame_center(metadata, frame, 4, 2, &materialized, &cropped));
    check_crop_metadata_matches(resolved, materialized);
    CHECK(materialized.crop_x == 2);
    CHECK(materialized.crop_y == 0);
    CHECK(materialized.planes[0].offset == 0);
    CHECK(materialized.planes[0].stride == 4);
    CHECK(materialized.planes[0].bytes == 8);
    CHECK(materialized.planes[1].offset == 8);
    CHECK(materialized.planes[1].stride == 4);
    CHECK(materialized.planes[1].bytes == 4);
    CHECK(materialized.bytes == 12);
    CHECK(cropped.size() == materialized.bytes);
    CHECK(std::vector<uint8_t>(cropped.begin() + 8, cropped.end()) ==
          std::vector<uint8_t>{12, 13, 14, 15});
}

TEST_CASE("crop raw NV16 frame preserves each chroma row") {
    FrameMetadata metadata;
    metadata.width = 8;
    metadata.height = 4;
    metadata.pixel_format = "nv16";
    metadata.stride = 8;
    metadata.bytes = 64;
    std::vector<uint8_t> frame(64);
    for (size_t i = 0; i < 32; ++i) frame[i] = static_cast<uint8_t>(i);
    for (size_t row = 0; row < 4; ++row) {
        for (size_t x = 0; x < 8; ++x) frame[32 + row * 8 + x] = static_cast<uint8_t>(50 + row * 10 + x);
    }
    FrameMetadata resolved;
    FrameMetadata materialized;
    std::vector<uint8_t> cropped;
    REQUIRE(resolve_frame_center_crop(metadata, frame, 4, 2, &resolved));
    REQUIRE(crop_frame_center(metadata, frame, 4, 2, &materialized, &cropped));
    check_crop_metadata_matches(resolved, materialized);
    CHECK(materialized.crop_x == 2);
    CHECK(materialized.crop_y == 1);
    CHECK(materialized.planes[0].offset == 0);
    CHECK(materialized.planes[0].stride == 4);
    CHECK(materialized.planes[0].bytes == 8);
    CHECK(materialized.planes[1].offset == 8);
    CHECK(materialized.planes[1].stride == 4);
    CHECK(materialized.planes[1].bytes == 8);
    CHECK(materialized.bytes == 16);
    CHECK(std::vector<uint8_t>(cropped.begin() + 8, cropped.end()) ==
          std::vector<uint8_t>{62, 63, 64, 65, 72, 73, 74, 75});
}

TEST_CASE("encode_rgb_to_bmp writes top-down 24-bit BMP") {
    std::vector<uint8_t> rgb = {255, 0, 0, 0, 255, 0};
    std::vector<uint8_t> bmp;

    REQUIRE(encode_rgb_to_bmp(rgb, 2, 1, &bmp));
    REQUIRE(bmp.size() == 62);
    CHECK(std::memcmp(bmp.data(), "BM", 2) == 0);
    CHECK(le32_at(bmp, 2) == 62);
    CHECK(le32_at(bmp, 10) == 54);
    CHECK(le32_at(bmp, 18) == 2);
    CHECK(le32_at(bmp, 22) == static_cast<uint32_t>(-1));
    CHECK(bmp[54] == 0);
    CHECK(bmp[55] == 0);
    CHECK(bmp[56] == 255);
    CHECK(bmp[57] == 0);
    CHECK(bmp[58] == 255);
    CHECK(bmp[59] == 0);
}

TEST_CASE("encode_frame_to_bmp converts raw frame to BMP pixels") {
    FrameMetadata metadata = frame_meta(2, 1, "uyvy");
    std::vector<uint8_t> uyvy = {128, 235, 128, 16};
    std::vector<uint8_t> bmp;

    REQUIRE(encode_frame_to_bmp(metadata, uyvy, &bmp));
    CHECK(std::memcmp(bmp.data(), "BM", 2) == 0);
    CHECK(le32_at(bmp, 18) == 2);
    CHECK(le32_at(bmp, 22) == static_cast<uint32_t>(-1));
    CHECK(bmp[54] == 255);
    CHECK(bmp[55] == 255);
    CHECK(bmp[56] == 255);
    CHECK(bmp[57] == 0);
    CHECK(bmp[58] == 0);
    CHECK(bmp[59] == 0);
}

TEST_CASE("encode_frame_to_bmp matches RGB conversion for all YUV formats") {
    const char* formats[] = {"uyvy", "yuyv", "nv12", "nv16"};
    const uint32_t width = 6;
    const uint32_t height = 4;
    const size_t pixels = static_cast<size_t>(width) * height;

    for (const char* format : formats) {
        CAPTURE(format);
        FrameMetadata metadata;
        metadata.width = width;
        metadata.height = height;
        metadata.pixel_format = format;
        const size_t frame_bytes = metadata.pixel_format == "nv12" ? pixels * 3 / 2
                                                                    : pixels * 2;
        metadata.stride = (metadata.pixel_format == "nv12") ? width : width * 2U;
        metadata.bytes = frame_bytes;

        std::vector<uint8_t> frame(frame_bytes);
        for (size_t i = 0; i < frame.size(); ++i) {
            frame[i] = static_cast<uint8_t>((i * 37U + 11U) & 0xffU);
        }

        std::vector<uint8_t> rgb;
        REQUIRE(convert_frame_to_rgb(metadata, frame, &rgb));
        REQUIRE(rgb.size() == pixels * 3);
        std::vector<uint8_t> expected_bmp;
        REQUIRE(encode_rgb_to_bmp(rgb, width, height, &expected_bmp));

        std::vector<uint8_t> bmp;
        REQUIRE(encode_frame_to_bmp(metadata, frame, &bmp));
        CHECK(bmp == expected_bmp);
    }
}

TEST_CASE("encode_frame_to_bmp rejects unsupported or truncated frames") {
    FrameMetadata metadata = frame_meta(2, 1, "uyvy");
    std::vector<uint8_t> bmp;
    CHECK_FALSE(encode_frame_to_bmp(metadata, std::vector<uint8_t>{128, 235, 128}, &bmp));

    metadata = frame_meta(3, 1, "uyvy");
    CHECK_FALSE(encode_frame_to_bmp(metadata, std::vector<uint8_t>(6, 128), &bmp));

    metadata = frame_meta(2, 1, "nv12");
    metadata.stride = 2;
    metadata.bytes = 3;
    CHECK_FALSE(encode_frame_to_bmp(metadata, std::vector<uint8_t>(2, 16), &bmp));

    std::vector<uint8_t> rgb;
    metadata = frame_meta(3, 2, "nv12");
    metadata.stride = 3;
    metadata.bytes = 9;
    CHECK_FALSE(encode_frame_to_bmp(metadata, std::vector<uint8_t>(9, 16), &bmp));
    CHECK_FALSE(convert_frame_to_rgb(metadata, std::vector<uint8_t>(9, 16), &rgb));

    metadata = frame_meta(2, 3, "nv12");
    metadata.stride = 2;
    metadata.bytes = 9;
    CHECK_FALSE(encode_frame_to_bmp(metadata, std::vector<uint8_t>(9, 16), &bmp));

    metadata = frame_meta(3, 2, "nv16");
    metadata.stride = 6;
    metadata.bytes = 12;
    CHECK_FALSE(encode_frame_to_bmp(metadata, std::vector<uint8_t>(12, 16), &bmp));

    metadata = frame_meta(2, 1, "rgb24");
    CHECK_FALSE(encode_frame_to_bmp(metadata, std::vector<uint8_t>(6, 128), &bmp));
}

TEST_CASE("convert_frame_to_rgb rejects oversized compact layouts without allocating") {
    // A layout whose derived byte count overflows size_t on 32-bit targets must
    // fail before either caller allocates output storage.
    FrameMetadata metadata = frame_meta(0xFFFFFFFEU, 0xFFFFFFFEU, "uyvy");
    std::vector<uint8_t> out;
    CHECK_FALSE(convert_frame_to_rgb(metadata, {}, &out));
    CHECK(out.empty());
    metadata.pixel_format = "nv12";
    CHECK_FALSE(convert_frame_to_rgb(metadata, {}, &out));
    CHECK(out.empty());
    CHECK_FALSE(encode_frame_to_bmp(metadata, {}, &out));
    CHECK(out.empty());
}

TEST_CASE("scale_rgb_nearest scales RGB image by nearest neighbor") {
    std::vector<uint8_t> rgb = {
        255, 0, 0,     0, 255, 0,
        0, 0, 255,     255, 255, 255,
    };
    std::vector<uint8_t> scaled;

    REQUIRE(scale_rgb_nearest(rgb, 2, 2, 4, 4, &scaled));
    REQUIRE(scaled.size() == 4 * 4 * 3);
    CHECK(std::vector<uint8_t>(scaled.begin(), scaled.begin() + 3) == std::vector<uint8_t>{255, 0, 0});
    CHECK(std::vector<uint8_t>(scaled.begin() + 9, scaled.begin() + 12) == std::vector<uint8_t>{0, 255, 0});
    CHECK(std::vector<uint8_t>(scaled.begin() + 36, scaled.begin() + 39) == std::vector<uint8_t>{0, 0, 255});
    CHECK(std::vector<uint8_t>(scaled.begin() + 45, scaled.begin() + 48) == std::vector<uint8_t>{255, 255, 255});
}

TEST_CASE("encode_rgb_to_png writes a valid RGB PNG envelope") {
    std::vector<uint8_t> rgb = {255, 0, 0, 0, 255, 0};
    std::vector<uint8_t> png;

    REQUIRE(encode_rgb_to_png(rgb, 2, 1, &png));
    REQUIRE(png.size() > 33);
    const uint8_t signature[] = {137, 80, 78, 71, 13, 10, 26, 10};
    CHECK(std::memcmp(png.data(), signature, sizeof(signature)) == 0);
    CHECK(be32_at(png, 8) == 13);
    CHECK(std::memcmp(png.data() + 12, "IHDR", 4) == 0);
    CHECK(be32_at(png, 16) == 2);
    CHECK(be32_at(png, 20) == 1);
    CHECK(png[24] == 8);
    CHECK(png[25] == 2);
    CHECK(std::memcmp(png.data() + png.size() - 12, "\0\0\0\0IEND", 8) == 0);
}

TEST_CASE("encode_frame_to_png converts raw frame to PNG") {
    FrameMetadata metadata = frame_meta(2, 1, "uyvy");
    std::vector<uint8_t> uyvy = {128, 235, 128, 16};
    std::vector<uint8_t> png;

    REQUIRE(encode_frame_to_png(metadata, uyvy, &png));
    REQUIRE(png.size() > 33);
    CHECK(std::memcmp(png.data(), "\x89PNG\r\n\x1a\n", 8) == 0);
    CHECK(be32_at(png, 16) == 2);
    CHECK(be32_at(png, 20) == 1);
}
