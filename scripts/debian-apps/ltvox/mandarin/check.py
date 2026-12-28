"""Check actual P8 syllables after term expansion, segmentation and tone sandhi."""
import os
from pathlib import Path
import subprocess
import sys
import tempfile

IPA = "--aico-ipa" in sys.argv
HERE = Path(__file__).resolve().parent
COMPONENT = Path(os.environ.get('LTVOX_BUILD', 'output/debian-apps/ltvox-build')) / 'components/ltvox'
SRC = COMPONENT / 'src'
LEX = COMPONENT / 'models/speech16.lex'


def probe(exe, lines):
    result = subprocess.run([exe, LEX], input=''.join(s+'\n' for s in lines),
                            text=True, stdout=subprocess.PIPE, check=True)
    rows = result.stdout.splitlines()
    assert len(rows) == len(lines)
    for original, row in zip(lines, rows):
        text, rc, unknown, codes = row.split('\t')
        assert rc == '0', (original, rc)
        yield text, int(unknown), codes.split()


def check(exe):
    cases = [row.split('\t') for row in (HERE / 'readings.tsv').read_text().splitlines()]
    # One-based Han position, expected pinyin and packed post-sandhi P8 code.
    reference = {'请把𠮷田的名字写在第一行。': '3:ji2:24af 12:hang2:244e',
                 '这碗𰻞𰻞面很好吃。': '3:biang2:2584 4:biang2:2584',
                 '𠮷': '1:ji2:24af', '𰻞': '1:biang2:2584', '㐂': '1:xi3:34b1'}
    count = 0
    for (line, expected), (text, unknown, codes) in zip(cases, probe(exe, [s for s, _ in cases])):
        assert line == text and unknown == 0, line
        assert len(codes) == len(line.translate(str.maketrans('', '', '、，。'))), line
        for item in (reference[line] if expected == '-' else expected).split():
            pos, label, code = item.split(':')
            assert codes[int(pos)-1] == code, (line, pos, label, codes)
            count += expected != '-'
    assert count == 101
    print(len(cases), 'inputs,', count, 'original targets and 7 newly supported positions passed')

    extra = {'背着我偷偷': (1, '43a4'), '背着孩子偷偷买礼物': (1, '43a4'),
             '背着课文': (1, '43a4'), '背起书包': (1, '13a4'),
             '弹着吉他': (1, '2409'), '子弹': (2, '4408'), '弹着点': (2, '2632'),
             '自传': (2, '4692'), '武林外传': (4, '4692'), '门外传来': (3, '2693'),
             '选中间的': (2, '16f2'), '入选中国队': (3, '16f2'), '选中文件': (2, '46f2')}
    for text, unknown, codes in probe(exe, list(extra)):
        pos, expected = extra[text]
        assert unknown == 0 and codes[pos-1] == expected, (text, codes)
    terms = {'Aico': '爱口', 'AICO': '爱口', 'Ａｉｃｏ': '爱口', 'Aico Link': '爱口 Link',
             '我叫aico。': '我叫爱口。', 'Aicore': 'Aicore', 'XAico': 'XAico', 'Aico3': 'Aico3'}
    if IPA:
        terms = {key: value.replace('爱口', 'aico') for key, value in terms.items()}
    for expected, (text, unknown, codes) in zip(terms.values(), probe(exe, list(terms))):
        assert text == expected and not unknown, text
        if text == '爱口':
            assert codes == ['4380', '33ed']
    for ch in ['𰀀', '兙']:
        actual, expected = probe(exe, ['前'+ch+'后', '前生僻字后'])
        assert actual[1] == 1 and actual[2] == expected[2]
    print('Context, split UTF-8, brand boundaries and fallback checks passed')


def sweep(exe):
    # Keep each chunk below the worst-case expansion to three two-phone syllables.
    ranges = [(0x3400, 0x4dc0), (0x4e00, 0xa000), (0xf900, 0xfb00),
              (0x20000, 0x2fa20), (0x30000, 0x33480)]
    rows = []
    for lo, hi in ranges:
        rows.extend(''.join(map(chr, range(i, min(i+32, hi)))) for i in range(lo, hi, 32))
    missing = 0
    for text, unknown, codes in probe(exe, rows):
        assert codes, text
        missing += unknown
    print(sum(map(len, rows)), 'code points including unassigned slots,', missing, 'fallbacks')


with tempfile.TemporaryDirectory() as tmp:
    exe = Path(tmp) / 'plan'
    flags = ['-fsanitize=address,undefined', '-fno-sanitize-recover=all'] if '--sanitize' in sys.argv else []
    if IPA:
        flags.append('-DLTVOX_AICO_IPA=1')
    subprocess.run([os.environ.get('CXX', 'c++'), '-std=c++17', '-O1', *flags,
                    '-I'+str(SRC/'engine'), '-I'+str(SRC/'opt/flow_text'),
                    HERE/'plan.cpp', SRC/'engine/text8.cpp', '-o', exe], check=True)
    check(exe)
    if '--sweep' in sys.argv:
        sweep(exe)
