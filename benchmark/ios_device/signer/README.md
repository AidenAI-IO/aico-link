# Aico WDA signing helper

This console-only helper signs an Appium WebDriverAgent device bundle on
Windows or macOS. `python -m ios_device.prepare` downloads and verifies the
runner, invokes this helper, installs the result and verifies WDA on the phone.
Passwords and 2FA codes are entered in the console, not command arguments.

Build with Rust 1.97.1 and Windows MSVC C++ Build Tools (or Xcode Command Line
Tools on macOS):

```sh
cargo build --release --locked --manifest-path benchmark/ios_device/signer/Cargo.toml
```

The setup command builds this automatically. For a built executable, set
`AICO_WDA_SIGNER` to its absolute path. No Xcode iOS SDK is needed: Appium's
prebuilt BSD-licensed device runner is signed locally. The helper obtains an
App ID/profile for the main app and recursively signs the `.xctest` bundle,
frameworks and dylibs. It does not register XCTest as an app extension or remove
the test bundle. It does not require App Groups or a VPN entitlement.

Certificate private keys and anisette state are stored by `KeyringStorage`
under `io.aiden.aico.wda-sign` (Windows Credential Manager or macOS Keychain).
The Apple password is not persisted. Renewal requires the original Apple team;
the helper fails when Apple's certificate quota is exhausted instead of
revoking other applications' certificates.
Identity retrieval and profile creation hold a cross-process lock for the Apple
ID, so simultaneous setups for different phones cannot overwrite the same
keyring key. A second setup asks you to finish the first and retry. Lock files
contain no credentials and use a hash of the normalized Apple ID as their name.

The anisette client description follows the [iloader 2.4.3](https://github.com/nab138/iloader) implementation
because older descriptions are refused by Apple's sign-in endpoint. Authentication
is a private Apple protocol and can require future compatibility updates. Use
`--anisette-url` on the Python setup command to select another HTTPS v3 provider.

## Local validation

Before committing signing or Windows setup changes, run these checks from the
repository root on Windows with Rust/MSVC installed:

```powershell
cargo fmt --check --manifest-path benchmark/ios_device/signer/Cargo.toml
cargo test --locked --manifest-path benchmark/ios_device/signer/Cargo.toml
cargo build --release --locked --manifest-path benchmark/ios_device/signer/Cargo.toml
cd benchmark
uv run --locked pytest -q tests/test_ios_provision.py tests/test_launcher.py
```

These checks cover compilation, profile validation, locking and process cleanup.
Verify installation, renewal and device control separately with a physical iPhone;
the automated tests do not establish device acceptance.

## Dependencies and attribution

This helper is original integration code using these external dependencies:

- [isideload](https://github.com/nab138/isideload), MIT, pinned to
  `326e56229d0727cb6e7b34c8cf03e37e2cd3e17d`: Apple authentication, anisette,
  device registration, certificate and provisioning APIs. Copyright Nicholas Sharp.
- [apple-codesign-quick](https://github.com/Dadoum/apple-crates), LGPL-2.1-or-later,
  version `0.1.0`: recursive Mach-O signing and CMS. Copyright its contributors.
- [Appium WebDriverAgent](https://github.com/appium/WebDriverAgent), BSD-3-Clause,
  version `16.15.3`: downloaded device runner; its license stays inside the
  downloaded bundle where supplied and is linked in the parent setup guide.

`Cargo.lock` pins all transitive dependencies. Their original licenses remain
applicable. Poki's setup architecture was used as a reference; Poki source is
not copied or linked by this helper.
