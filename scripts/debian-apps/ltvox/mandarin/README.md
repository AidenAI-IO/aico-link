# Mandarin frontend regression tests

After building LtVox, run `python3 scripts/debian-apps/ltvox/mandarin/check.py --aico-ipa`
from the repository root with a C++17 compiler.
Use `--sanitize --sweep` with Clang to include address and undefined behavior checks
over the input ranges handled by the supplementary lexicon and the dense dictionary.
The sweep includes unassigned code points and checks planning, not pronunciation quality.

The host probe passes one byte at a time through TriTerms and examines the Mandarin
phones produced by ch8_text_plan with the unmodified speech16.lex. The TSV stores
one-based Han positions, expected pinyin after tone sandhi and packed P8 values
(tone shifted by 12, rhyme by 5, then initial). A dash marks the five input lines
previously rejected with -5. Their new expectations are in check.py.

The extension table is generated from the first listed pronunciation in PyPinyin
0.56.0 (MIT, see licenses/PYPINYIN.txt) plus four explicit variants. To reproduce it,
install that version in a development environment and run `python3 scripts/debian-apps/ltvox/extended_han.py`.
The checked-in table needs no Python library at runtime. It uses one 32-bit key per
character with the low 11 bits indexing a shared 16-bit phone code. Extended Han
characters with no mapping, and empty dense entries, are spoken as 生僻字 and counted
in Ch8TextStat.unknown_han. The normal chunk splitter retries smaller spans when
that expansion would exceed the plan budget. Invalid UTF-8 remains an error.

The Debian build enables the English brand pronunciation /ˈaɪkoʊ/ with
`-DLTVOX_AICO_IPA=1` and the test enables it with `--aico-ipa`. This tests the
AY1 K OW0 phone sequence and stress in the English plan. With the flag
omitted the streaming term table keeps the Mandarin alias 爱口.
The switch selects a predefined pronunciation and does not parse IPA input.
