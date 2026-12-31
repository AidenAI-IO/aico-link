#!/usr/bin/env python3
"""Export Silero VAD 6.2 LSTM and decoder weights for split RKNN inference.

SVLW v2 stores gates in TorchScript order. The encoder is a separate RKNN graph.
"""

from __future__ import annotations

import argparse
import struct
import zipfile
from pathlib import Path


ROOT = "VADr_v6_10_25_noths_re/data"
HIDDEN = 128

LSTM_DECODER_FILES = {
    "lstm_W": 11,
    "lstm_R": 12,
    "lstm_B_ih": 13,
    "lstm_B_hh": 14,
    "decoder_weight": 15,
    "decoder_bias": 16,
}


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--jit", required=True, help="input silero_vad_6_2.jit path")
    parser.add_argument("--output", required=True, help="output LSTM/decoder weights path")
    return parser.parse_args()


def read_member(zf: zipfile.ZipFile, index: int) -> bytes:
    name = f"{ROOT}/{index}"
    try:
        return zf.read(name)
    except KeyError as exc:
        raise SystemExit(f"missing TorchScript member {name}") from exc


def expect_bytes(label: str, data: bytes, expected: int) -> None:
    if len(data) != expected:
        raise SystemExit(f"{label} has {len(data)} bytes, expected {expected}")


def main() -> int:
    args = parse_args()
    output = Path(args.output)
    output.parent.mkdir(parents=True, exist_ok=True)

    with zipfile.ZipFile(args.jit) as zf:
        lstm_w = read_member(zf, LSTM_DECODER_FILES["lstm_W"])
        lstm_r = read_member(zf, LSTM_DECODER_FILES["lstm_R"])
        bias_ih = read_member(zf, LSTM_DECODER_FILES["lstm_B_ih"])
        bias_hh = read_member(zf, LSTM_DECODER_FILES["lstm_B_hh"])
        decoder_weight = read_member(zf, LSTM_DECODER_FILES["decoder_weight"])
        decoder_bias = read_member(zf, LSTM_DECODER_FILES["decoder_bias"])

        expect_bytes("lstm_W", lstm_w, 4 * HIDDEN * HIDDEN * 4)
        expect_bytes("lstm_R", lstm_r, 4 * HIDDEN * HIDDEN * 4)
        expect_bytes("lstm_B_ih", bias_ih, 4 * HIDDEN * 4)
        expect_bytes("lstm_B_hh", bias_hh, 4 * HIDDEN * 4)
        expect_bytes("decoder_weight", decoder_weight, HIDDEN * 4)
        expect_bytes("decoder_bias", decoder_bias, 4)

    with output.open("wb") as out:
        out.write(b"SVLW")
        out.write(struct.pack("<III", 2, HIDDEN, HIDDEN))
        out.write(lstm_w)
        out.write(lstm_r)
        out.write(bias_ih + bias_hh)
        out.write(decoder_weight)
        out.write(decoder_bias)

    print(f"Wrote {output} ({output.stat().st_size} bytes)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
