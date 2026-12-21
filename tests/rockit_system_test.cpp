#include "doctest.h"
#include "rockit_system.h"

namespace {
int starts = 0;
int exits = 0;
bool fail_init = false;
}

extern "C" int RK_MPI_SYS_Init() {
    ++starts;
    return fail_init ? -1 : 0;
}

extern "C" int RK_MPI_SYS_Exit() {
    ++exits;
    return 0;
}

TEST_CASE("Rockit keeps SYS lazy and resident only for a process that opts in") {
    // SDK and audio clients still tear down after their last reference.
    REQUIRE(aico::acquire_rockit_system());
    REQUIRE(aico::acquire_rockit_system());
    aico::release_rockit_system();
    CHECK(exits == 0);
    aico::release_rockit_system();
    CHECK(starts == 1);
    CHECK(exits == 1);

    aico::retain_rockit_system_for_process();
    CHECK(starts == 1);
    fail_init = true;
    CHECK_FALSE(aico::acquire_rockit_system());
    fail_init = false;
    // Video-only: a DMA pool and VENC channel, no permanent JPEG channel.
    // Both go away at each disconnect, in either order.
    for (int i = 0; i < 3; ++i) {
        REQUIRE(aico::acquire_rockit_system());
        REQUIRE(aico::acquire_rockit_system());
        aico::release_rockit_system();
        aico::release_rockit_system();
        CHECK(starts == 3);
        CHECK(exits == 1);
    }
}
