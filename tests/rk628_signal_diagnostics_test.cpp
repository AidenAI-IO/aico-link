#include "doctest.h"
#include "rk628_signal_diagnostics.h"

#include <cerrno>
#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <map>
#include <unistd.h>

namespace {
struct SignalFixture {
    std::string root;
    SignalFixture() {
        char path[] = "/tmp/aico-rk628-signal-XXXXXX";
        const char* directory = mkdtemp(path);
        REQUIRE(directory != nullptr);
        root = directory;
        const std::map<unsigned, unsigned> values = {
            {0x3009c, 2985}, {0x3014c, 2200U << 16}, {0x30150, 1920},
            {0x30168, 1080}, {0x30170, 1125}, {0x303a4, 16U << 24}, {0x30824, 0xf00}
        };
        std::ofstream ranges(root + "/range"), registers(root + "/registers");
        // A printable range includes an extra register before the target, and
        // there are gaps between ranges. Offset calculation must handle both.
        const unsigned blocks[][2] = {
            {0x30098, 0x3009c}, {0x30148, 0x30150}, {0x30164, 0x30170},
            {0x303a0, 0x303a4}, {0x30820, 0x30828}
        };
        for (const auto& block : blocks) {
            char line[64];
            snprintf(line, sizeof(line), "%x-%x\n", block[0], block[1]);
            ranges << line;
            for (unsigned reg = block[0]; reg <= block[1]; reg += 4) {
                const auto value = values.find(reg);
                snprintf(line, sizeof(line), "%05x: %08x\n", reg,
                         value == values.end() ? 0 : value->second);
                registers << line;
            }
        }
    }
    ~SignalFixture() {
        unlink((root + "/range").c_str());
        unlink((root + "/registers").c_str());
        rmdir(root.c_str());
    }
};
}  // namespace

TEST_CASE("RK628 snapshots read sparse register ranges and decode live lock and measured timing") {
    SignalFixture fixture;
    aico::Rk628SignalSnapshot snapshot;
    REQUIRE(aico::read_rk628_signal_snapshot(fixture.root, &snapshot) == 0);
    CHECK(snapshot.scdc_before == 0xf00);
    CHECK(snapshot.scdc_after == 0xf00);
    CHECK(snapshot.width == 1920);
    CHECK(snapshot.height == 1080);
    CHECK(snapshot.htotal == 2200);
    CHECK(snapshot.vtotal == 1125);
    CHECK(snapshot.clock_count == 2985);
    CHECK(snapshot.avi_vic == 16);

    auto recovered = snapshot;
    recovered.clock_count++;
    CHECK(aico::rk628_same_locked_mode(snapshot, recovered));
    SUBCASE("lock dropped during sample") { recovered.scdc_after = 0x700; }
    SUBCASE("receiver still training") { recovered.scdc_before = 0; }
    SUBCASE("same dimensions, different frame rate") { recovered.clock_count = 1492; }
    SUBCASE("changed total timing") { recovered.htotal = 2640; }
    SUBCASE("different AVI mode") { recovered.avi_vic = 31; }
    CHECK_FALSE(aico::rk628_same_locked_mode(snapshot, recovered));
}

TEST_CASE("Only a complete loss of both locks and timing can skip RK628 stream resume") {
    aico::Rk628SignalSnapshot signal;
    CHECK(aico::rk628_signal_absent(signal));
    SUBCASE("clock present") { signal.clock_count = 2985; }
    SUBCASE("measured input") { signal.width = 1920; }
    SUBCASE("training") { signal.scdc_after = 0x100; }
    SUBCASE("transient lock") { signal.scdc_before = 0xf00; }
    CHECK_FALSE(aico::rk628_signal_absent(signal));
}

TEST_CASE("RK628 diagnostics reject invalid layouts and preserve the previous snapshot on read errors") {
    SignalFixture fixture;
    aico::Rk628SignalSnapshot snapshot;
    snapshot.width = 123;
    SUBCASE("unavailable debugfs") {
        CHECK(aico::read_rk628_signal_snapshot(fixture.root + "/missing", &snapshot) == ENOENT);
    }
    SUBCASE("overlapping ranges") {
        std::ofstream(fixture.root + "/range") << "30000-30824\n30820-30828\n";
        CHECK(aico::read_rk628_signal_snapshot(fixture.root, &snapshot) == EINVAL);
    }
    SUBCASE("register read failed") {
        std::fstream registers(fixture.root + "/registers", std::ios::in | std::ios::out);
        registers.seekp(-25, std::ios::end);
        registers << "XXXXXXXX\n";
        registers.close();
        CHECK(aico::read_rk628_signal_snapshot(fixture.root, &snapshot) == EIO);
    }
    SUBCASE("register layout changed") {
        std::ofstream(fixture.root + "/registers") << "00000: 00000000\n";
        CHECK(aico::read_rk628_signal_snapshot(fixture.root, &snapshot) == EIO);
    }
    CHECK(snapshot.width == 123);
}
