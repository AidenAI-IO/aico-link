# Contribution Guide

This repository contains the Aico Link development-board firmware, C++ hardware
services and SDK, the Aico AI Agent runtime, Debian and OTA tooling, web
applications, benchmarks, and their tests. Keep changes focused on the
component being modified and preserve the interfaces between these parts.

## Development and testing workflow

The test commands in this section apply when the current task changes this
repository's source, tests, scripts, configuration, or documentation, or when
the user explicitly asks to test this repository. Work confined to sibling
repositories (for example, `aiden-mcu` or `aiden-design`) does not trigger
`aico-link-firmware` checks. An edit limited to this `AGENTS.md` guidance does not
require a firmware test run.

1. Work from the repository root unless a component's documentation says
   otherwise.
2. After changes within this repository, optionally run the local test suite:

   ```bash
   make check
   ```

   This is the recommended local check, but it is not required unless the user
   explicitly requests testing. It covers the shared contracts, host C++ tests,
   focused Go and web checks, and a small benchmark sample. Do not replace it
   with an unscoped local test command; the test image supplies the pinned
   toolchains and dependencies.
3. CI runs the full validation profile before merging. Run it locally only when
   explicitly requested or when investigating a full-suite failure:

   ```bash
   make check-full
   ```

   Use `bash scripts/run_tests_in_docker.sh --list` to discover focused suites.
   Run `make check-docker` only when a test explicitly needs access to the host
   Docker socket.

State whether tests were run or skipped. If testing is requested but the required
Docker environment is unavailable, report that limitation instead of silently
treating the change as tested.

## Setup and repository map

Clone the repository with its MobileGym submodule:

```bash
git clone --recursive <repository-url>
```

For an existing checkout, initialize MobileGym with
`git submodule update --init --recursive benchmark/mobilegym/vendor/mobilegym`.
The `pico-sdk/` BSP is vendored directly in this repository; it requires no
submodule initialization. Avoid editing vendored or submodule contents unless
the task explicitly targets those dependencies.

The main areas are:

- `src/`: C++ SDK and hardware services, the Go Agent under `src/agent/`, and
  web components.
- `tests/`: C++ host tests, contract tests, web tests, script tests, and the
  authoritative `test-manifest.yaml`.
- `scripts/`: Docker test runners, Debian and OTA tooling, and release checks.
- `overlay-debian/`: Debian rootfs files, systemd units, and device helpers.
- `pico-sdk/`: vendored Luckfox/Rockchip BSP, kernel, bootloader, and build tools.
- `benchmark/` and `skillopt/`: Python benchmark and SkillOpt projects.
- `docs/`: build, architecture, operations, and contributor documentation.

The normal host workflow requires Docker. The pinned test image supplies the
supported compiler and language toolchains; do not assume that host-installed
dependencies reproduce CI.

## Repository conventions

- Write documentation, documentation updates, and user-facing technical
  explanations in English, except under `docs-zh/`. Keep terminology and links
  consistent with the existing documentation under `docs/`.
- `docs-zh/` is the Simplified Chinese translation of `docs/` and mirrors it
  file for file: same paths, front matter keys, heading structure, code
  blocks, and link destinations (images point back to the English copy under
  `docs/`; in-page `#fragment` anchors follow the translated headings). When a change adds, removes, moves, or edits a page in `docs/`,
  make the matching change in `docs-zh/` in the same pull request, including
  translated `_category_.json` labels for new sections.
- Prefer small, reviewable changes that follow the existing source of truth.
  Update tests and relevant documentation when behavior, configuration,
  protocols, deployment, or operator workflows change.
- Before-and-after screenshots are optional for frontend UI pull requests.
  To include screenshots from a simulated environment or physical device in
  the PR description, use `gh pr create` or `gh pr edit` with
  `--attach ./before.png --attach ./after.png`. Skip this step if you lack
  push access to the base repository. If `gh` is unavailable, recommend installing
  [GitHub CLI](https://cli.github.com/). If the installed version lacks
  `--attach`, recommend upgrading it. Do not commit these screenshots to any
  branch.
- Add a test only when it is necessary. A change does not need a new test by
  default; add one when it protects a behavior or invariant that existing
  tests do not cover and whose breakage would be a real bug. Extend an
  existing test before adding a near-duplicate, and prefer one parametrized
  test over several copies. When an existing test is redundant or low value,
  delete it rather than updating it.
- Do not add tests that only restate data, configuration, or source text.
  This includes, for example:
  - counts of cases, tasks, suites, or other entries;
  - full copies of ID lists, catalog entries, or committed fixture values;
  - strings, element IDs, or function names copied from workflow YAML,
    embedded HTML/JS, shell scripts, or other source files;
  - per-entry checks that a committed config value equals what the file
    already says, or that a name or attribute exists.
  Such tests change with every routine edit and catch nothing. Test selection
  and validation logic on small synthetic fixtures, and limit checks against
  committed data to invariants that must hold for every entry.
- C and C++ code follows the C11/C++11 settings in `CMakeLists.txt`. Preserve
  existing formatting and public headers/interfaces. Put host-native tests in
  `tests/` and use the existing CMake test structure.
- Go code lives under `src/agent/`; run formatting through the repository's
  test workflow and do not hand-edit generated dependency metadata without a
  reason.
- Keep hardware-specific work separate from host-only changes. Do not flash
  devices, overwrite userdata, or change release artifacts unless the task
  explicitly requires it.
- Do not commit credentials, API keys, device-specific secrets, local
  environment files, build output, or generated reports. Treat files under
  `keys/` and deployment configuration as sensitive.
- Avoid modifying vendored or submodule content unless the task specifically
  targets that dependency. Preserve submodule state when working on the main
  project.

## Common entry points

- `Makefile`: Docker-backed build and test entry points.
- `src/`: C++ SDK/services, the Go Agent, and web components.
- `tests/`: C++, contract, web, script, and manifest-driven tests.
- `scripts/run_tests_in_docker.sh`: test profiles and individual suites.
- `docs/`: English build, architecture, operations, and contributor
  documentation; `docs-zh/` holds its Simplified Chinese translation.
- `README.md`: project scope, setup, hardware, and contribution overview.

Read the relevant component documentation before making changes, especially
the build and testing guides in `docs/01-getting-started/`.
