---
sidebar_position: 6
---

# OTA 网关配置

在配置网页打开**固件更新 → OTA 网关**。填写可信、兼容 Aico 的网关 HTTPS 基础地址，不要附加 `/v1/firmware/` 或 `/apt`。留空恢复默认值 `https://ota.aico.link`。

## 设备配置

配置网页将设置写入 `/userdata/agent/agent.toml`。手动修改时请编辑已有的配置表，不要重复添加：

```toml
[advanced_settings.runtime.ota]
gateway_url = "https://ota.aico.link"
```

地址中不要包含凭据、查询参数或片段。旧的 `github_proxy_url` 设置会被忽略，不会自动转换为网关。以下命令只查看生效的基础地址，不启动更新：

```bash
/usr/lib/aico/ota gateway
```

## 更新行为

- 设备只请求一次 `<base>/v1/firmware/<channel>/manifest.json`。网关负责从发布列表中选取该通道最高的固件版本，跳过草稿和仅含业务包的发布。旧通道使用 `latest`。
- 设备校验原始签名清单，按 `<base>/v1/firmware/<version>/<file>` 下载镜像，不使用清单内的上游地址。例如，`dev` 通道的新版本发布不会改变已选定的 `dev-v0.0.170/rootfs.img.tar.gz`。显式指定的 `manifest_url` 和第三方仓库仍然直连。
- 混合更新程序在检查业务包之前（包括系统 OTA 启动确认后）按当前平台约定配置 `<base>/apt`。在此之前，手动运行 `apt` 仍使用上次生成的软件源。手动编辑的软件源会在下次混合更新检查时被覆盖。
- 固件签名、哈希、APT 签名和通道校验仍然有效。此设置不影响系统代理、Debian 镜像源或其他 GitHub 流量。
