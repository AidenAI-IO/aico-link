#pragma once

#include "doctest.h"
#include <cstdlib>
#include <string>
#include <unistd.h>

namespace test_support {

// Reserve the directory, leaving the socket path free for bind().
class TempSocketPath {
    static std::string make_directory() {
        char name[] = "/tmp/aico_uds_XXXXXX";
        char* directory = ::mkdtemp(name);
        REQUIRE(directory != nullptr);
        return directory;
    }

    const std::string directory_;

public:
    const std::string path;

    TempSocketPath() : directory_(make_directory()), path(directory_ + "/service.sock") {}

    ~TempSocketPath() {
        ::unlink(path.c_str());
        ::rmdir(directory_.c_str());
    }

    TempSocketPath(const TempSocketPath&) = delete;
    TempSocketPath& operator=(const TempSocketPath&) = delete;
};

}  // namespace test_support
