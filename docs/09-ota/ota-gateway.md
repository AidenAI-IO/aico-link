---
sidebar_position: 6
---

# OTA Gateway Configuration

In Config Web, open **Firmware update → OTA Gateway**. Enter the HTTPS base URL of a trusted Aico-compatible gateway, without `/v1/firmware/` or `/apt`. Leave the field blank to restore `https://ota.aico.link`.

## Device configuration

Config Web writes the setting to `/userdata/agent/agent.toml`. Edit the existing table rather than adding it twice:

```toml
[advanced_settings.runtime.ota]
gateway_url = "https://ota.aico.link"
```

Do not include credentials, a query or a fragment. The old `github_proxy_url` setting is ignored, not converted into a gateway. Check the effective base without starting an update:

```bash
/usr/lib/aico/ota gateway
```

## Update behavior

- The device requests `<base>/v1/firmware/<channel>/manifest.json` once per check. The gateway selects the highest firmware version for that channel, skipping drafts and package-only releases. Legacy channels use `latest`.
- The device verifies the original signed manifest and downloads images from `<base>/v1/firmware/<version>/<file>`, ignoring embedded upstream URLs. For example, a new `dev` release cannot change a selected `dev-v0.0.170/rootfs.img.tar.gz` path. Explicit `manifest_url` and third-party repositories remain direct.
- Before checking business packages, including after a confirmed system OTA, the hybrid updater configures `<base>/apt` for the active platform contract. Manual `apt` commands use the last generated source until this step runs. The next hybrid check replaces manual source edits.
- Firmware signatures, hashes, APT signatures and channel checks still apply. This setting does not change system proxies, Debian mirrors or other GitHub traffic.
