#include "doctest.h"
#include "frame_active_area.h"
#include <algorithm>
#include <vector>

TEST_CASE("H264 active area follows the exact source frame across same-size rotation") {
    const uint32_t width = 128, height = 72, stride = 144;
    std::vector<uint8_t> luma(stride * height, 16);
    const auto fill = [&](uint32_t x, uint32_t y, uint32_t w, uint32_t h) {
        std::fill(luma.begin(), luma.end(), 16);
        for (uint32_t row = y; row < y + h; ++row)
            std::fill(luma.begin() + row * stride + x, luma.begin() + row * stride + x + w, 200);
    };
    aico::FrameActiveArea area;
    fill(44, 0, 40, 72);
    REQUIRE(aico::detect_luma_active_area(luma.data(), luma.size(), width, height, stride, &area));
    CHECK(area.x == 44); CHECK(area.width == 40); CHECK(area.y == 0); CHECK(area.height == 72);
    fill(0, 16, 128, 40);
    REQUIRE(aico::detect_luma_active_area(luma.data(), luma.size(), width, height, stride, &area));
    CHECK(area.x == 0); CHECK(area.width == 128); CHECK(area.y == 16); CHECK(area.height == 40);
    fill(0, 0, 128, 72);
    REQUIRE(aico::detect_luma_active_area(luma.data(), luma.size(), width, height, stride, &area));
    CHECK(area.width == width); CHECK(area.height == height);
    std::fill(luma.begin(), luma.end(), 16);
    CHECK_FALSE(aico::detect_luma_active_area(luma.data(), luma.size(), width, height, stride, &area));
    CHECK_FALSE(aico::detect_luma_active_area(luma.data(), 10, width, height, stride, &area));
}
