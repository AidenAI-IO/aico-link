# LtVox on RV1106

The Debian apps build uses the [ESP32-S3 source](https://github.com/lotsbiss/ltvox-esp32c3/tree/f2b93774ddef9b321db37f447f03d38f5ebe9dd9).
The commit and archive SHA-256 are pinned in [the builder](../container-build-ltvox.sh).
It verifies the archive in `.cache/debian-apps/ltvox/` before extracting it and
applies `rv1106.patch` only to the build directory. Rebuild from the repository root.

```bash
scripts/debian-apps/build-apps.sh builder
scripts/debian-apps/build-apps.sh ltvox
python3 scripts/debian-apps/ltvox/mandarin/check.py --aico-ipa --sweep
```

The standalone target needs neither Go nor OpenCV. Set `LTVOX_BUILD` to the
extracted `ltvox-build` directory when using a custom Debian output root.
See [the host tests](mandarin/README.md) for coverage and table generation.

The port uses ARMv7 NEON for quantized projections and C++ kernels for the
remaining Xtensa-specific paths. It transposes panels on demand. The linked
U16 models and lexicon require no additional runtime data directory.
`aico-business` installs `/usr/lib/aico/ltvox` and the Apache-2.0 license,
attributions, PyPinyin and CMUdict notices, and build provenance under
`/usr/share/doc/aico-business/ltvox/`.

The binary reads one UTF-8 utterance (1 to 4095 bytes) from stdin and emits
raw 16 kHz mono signed little-endian PCM16 on stdout. For a silent board check
of the default preset, the following command should produce SHA-256
`118ce23ac89c9721a15cfca0a7215c40f0d8846618a00048839292b879317a8c`.

```bash
printf '%s' '[02][m1][s15]你好，我是Aico。' | /usr/lib/aico/ltvox | sha256sum
```

[Agent audio features](../../../docs/05-agent/audio-features.md#local-ltvox-default)
describes the selection, playback and speed behavior.
