// Host-only probe for the actual streaming term substitutions and P8 phone rows.
#include "text8.h"
#include "tri_terms.h"
#include <cassert>
#include <cstring>
#include <fstream>
#include <iostream>
#include <iterator>
#include <string>
#include <vector>

static int oneByte(void* context, char* dst, size_t capacity) {
    auto& text = *static_cast<const char**>(context);
    if (!*text || !capacity) return 0;
    *dst = *text++;
    return 1;
}

static int32_t count(const char* data) {
    int32_t n;
    std::memcpy(&n, data, sizeof n);
    return n;
}

int main(int argc, char** argv) {
    assert(argc == 2);
    std::ifstream file(argv[1], std::ios::binary);
    std::string lex(std::istreambuf_iterator<char>(file), {});
    assert(!lex.empty());
    std::vector<uint64_t> scratch((ch8_text_bytes()+7)/8);
    alignas(8) char plan[CH8_PLAN_MAX];
    std::string line;
    while (std::getline(std::cin, line)) {
        const char* input = line.c_str();
        TriTerms terms(oneByte, &input);
        std::string text;
        char buf[7];
        int n;
        while ((n = terms.read(buf, sizeof buf)) > 0) text.append(buf, n);
        assert(n == 0 && terms.consumed() == line.size());
        Ch8TextStat stats{};
        int rc = ch8_text_plan(lex.data(), lex.size(), text.data(), text.size(), 3,
                               scratch.data(), scratch.size()*8, plan, sizeof plan, &stats);
        std::cout << text << '\t' << (rc < 0 ? rc : 0) << '\t' << stats.unknown_han << '\t';
#if LTVOX_AICO_IPA
        if (text == "aico") {
            // The P8 plan has start/end rows surrounding AY1, K and OW0.
            assert(rc > 0 && stats.spelled == 0 && stats.parts == 1 && stats.phones == 5);
            assert(count(plan+16) == 1);
            const char* phones = plan+16+20+212;
            assert(phones[0] == 33 && phones[1] == 1);
            assert(phones[212] == 12 && phones[213] == 4);
            assert(phones[424] == 39 && phones[425] == 3);
        }
#endif
        if (rc > 0) {
            int offset = 16;
            for (int i = 0; i < count(plan+12); ++i) {
                bool english = count(plan+offset);
                int rows = count(plan+offset+16);
                offset += 20;
                int initial = 0;
                for (int j = 0; j < rows; ++j, offset += 212) {
                    if (english) continue;
                    int id = plan[offset], tone = plan[offset+1];
                    if (id >= 4 && id < 25) initial = id;
                    if (id >= 25) {
                        std::cout << std::hex << ((tone<<12) | (id<<5) | initial) << ' ' << std::dec;
                        initial = 0;
                    }
                }
            }
            assert(offset == rc);
        }
        std::cout << '\n';
    }
}
