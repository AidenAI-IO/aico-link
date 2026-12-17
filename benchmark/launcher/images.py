"""Local aico-link images and background image builds."""

from __future__ import annotations

import os
import threading
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Callable, Mapping

from runner.environment import tail_text

from . import IMAGE_REPOSITORY, validation
from .docker import Docker, DockerError
from .net import PROXY_VARIABLES, host_proxy_args
from .store import Store, now_iso
from .system import System

BUILD_LOG_TAIL_BYTES = 64 * 1024
DOCKERFILE = Path("docker") / "dev" / "Dockerfile"
PACKAGE_OWNER = "AidenAI-IO"
PUBLISHED_REPOSITORY = f"{PACKAGE_OWNER.lower()}/{IMAGE_REPOSITORY}"


def repo_commit(system: System, repo_root: Path) -> str:
    result = system.run(["git", "rev-parse", "HEAD"], cwd=repo_root, timeout=10)
    return result.stdout.strip() if result.returncode == 0 else ""


def repo_dirty(system: System, repo_root: Path) -> bool:
    # Untracked files count: docker build sends them in the build context.
    # git status still honours .gitignore, so build output and .cache stay out.
    result = system.run(["git", "status", "--porcelain"], cwd=repo_root, timeout=20)
    return result.returncode == 0 and bool(result.stdout.strip())


def default_tag(system: System, repo_root: Path) -> str:
    commit = repo_commit(system, repo_root)
    tag = f"local-{commit[:7]}" if commit else "local"
    if repo_dirty(system, repo_root):
        tag += "-dirty"
    return tag


def build_command(
    *,
    repo_root: Path,
    image_ref: str,
    version: str,
    commit: str,
    settings: dict[str, Any],
    environ: Mapping[str, str],
) -> list[str]:
    build_settings = settings.get("build") or {}
    args: dict[str, str] = {"AICO_VERSION": version, "AICO_COMMIT": commit or "unknown"}
    # The Dockerfile owns the defaults; only override what the user set.
    if build_settings.get("base_image"):
        args["BASE_IMAGE"] = str(build_settings["base_image"])
    if build_settings.get("go_download_base"):
        args["GO_DOWNLOAD_BASE"] = str(build_settings["go_download_base"])
    # A Go module mirror configured on the host (for example goproxy.cn)
    # applies to the image build as well.
    if environ.get("GOPROXY"):
        args["GOPROXY"] = str(environ["GOPROXY"])
    if settings.get("pass_host_proxy"):
        args.update(host_proxy_args(environ))
    command = ["docker", "build", "-f", str(repo_root / DOCKERFILE)]
    if settings.get("pass_host_proxy") and args.keys() & set(PROXY_VARIABLES):
        # Lets a rewritten loopback proxy resolve during the build on Linux too.
        command.extend(["--add-host", "host.docker.internal:host-gateway"])
    for key, value in args.items():
        command.extend(["--build-arg", f"{key}={value}"])
    command.extend(["-t", image_ref, str(repo_root)])
    return command


class ImageManager:
    def __init__(
        self, *, store: Store, docker: Docker, system: System, state_dir: Path, repo_root: Path
    ) -> None:
        self.store = store
        self.docker = docker
        self.system = system
        self.repo_root = repo_root
        self.builds_dir = Path(state_dir) / "builds"
        self._lock = threading.Lock()
        self._mark_interrupted_builds()

    def _mark_interrupted_builds(self) -> None:
        for build in self.store.builds():
            if build.get("status") == "running":
                self.store.patch_build(
                    build["id"], status="failed", finished_at=now_iso(),
                    error="The launcher exited while this build was running.",
                )

    def list_images(self) -> list[dict[str, Any]]:
        return self.docker.list_images(IMAGE_REPOSITORY)

    def published_images(self) -> list[str]:
        try:
            tags = self.system.public_ghcr_tags(PUBLISHED_REPOSITORY)
        except (OSError, ValueError):
            # Private packages need an authenticated reader. Let gh handle the
            # credentials rather than passing them through the launcher or UI.
            result = self.system.run([
                "gh", "api", "--hostname", "github.com", "--paginate",
                f"/orgs/{PACKAGE_OWNER}/packages/container/{IMAGE_REPOSITORY}/versions?per_page=100",
                "--jq", ".[].metadata.container.tags[]",
            ], timeout=15)
            if result.returncode != 0:
                raise DockerError("Could not list GitHub Packages images.") from None
            tags = result.stdout.splitlines()
        refs = set()
        for tag in tags:
            try:
                refs.add(f"ghcr.io/{PUBLISHED_REPOSITORY}:{validation.image_tag(tag)}")
            except validation.ValidationError:
                continue
        return sorted(refs)

    def _log_path(self, build_id: str) -> Path:
        return self.builds_dir / f"{build_id}.log"

    def build_payload(self, record: dict[str, Any], *, with_log: bool = True) -> dict[str, Any]:
        payload = {
            "id": record.get("id", ""),
            "status": record.get("status", ""),
            "image_ref": record.get("image_ref", ""),
            "started_at": record.get("started_at", ""),
            "finished_at": record.get("finished_at", ""),
            "log_tail": "",
        }
        if with_log:
            payload["log_tail"] = tail_text(self._log_path(payload["id"]), BUILD_LOG_TAIL_BYTES)
            if record.get("error") and record.get("status") == "failed" and not payload["log_tail"]:
                payload["log_tail"] = str(record["error"])
        return payload

    def builds(self) -> list[dict[str, Any]]:
        return [self.build_payload(item, with_log=False) for item in self.store.builds()]

    def get_build(self, build_id: str) -> dict[str, Any] | None:
        record = self.store.build(validation.build_id(build_id))
        return self.build_payload(record) if record else None

    def start_build(self, tag: str | None = None) -> dict[str, Any]:
        record = self.prepare_build(tag)
        self.reserve_build(record)
        try:
            threading.Thread(
                target=self.run_build, args=(record,), daemon=True, name=f"launcher-build-{record['id']}",
            ).start()
        except Exception as exc:
            self.fail_build(record, exc)
            raise
        return self.build_payload(record)

    def fail_build(
        self, record: dict[str, Any], exc: Exception, *, restore_instance: dict[str, Any] | None = None,
    ) -> None:
        failed = dict(record, status="failed", finished_at=now_iso(), error=str(exc) or exc.__class__.__name__)
        self.store.put_build(failed, instance=restore_instance)

    def prepare_build(self, tag: str | None = None) -> dict[str, Any]:
        """Prepare a build record without claiming the build slot."""
        tag = validation.image_tag(tag) if tag else default_tag(self.system, self.repo_root)
        stamp = datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S")
        return {
            "id": f"{stamp}-{os.urandom(3).hex()}",
            "status": "running",
            "image_ref": f"{IMAGE_REPOSITORY}:{tag}",
            "tag": tag,
            "started_at": now_iso(),
            "finished_at": "",
            "error": "",
        }

    def reserve_build(
        self, record: dict[str, Any], *, instance: dict[str, Any] | None = None,
    ) -> None:
        """Claim the single build slot before a reload stops a running instance."""
        with self._lock:
            for build in self.store.builds():
                if build.get("status") == "running":
                    raise BuildConflict(
                        f"{build.get('image_ref')} is still building; wait for it to finish."
                    )
            self.store.put_build(record, instance=instance)

    def run_build(self, record: dict[str, Any], *, should_stop: Callable[[], bool] | None = None) -> bool:
        """Run a reserved build in the caller's worker."""
        build_id = record["id"]
        log_path = self._log_path(build_id)
        try:
            log_path.parent.mkdir(parents=True, exist_ok=True)
            command = build_command(
                repo_root=self.repo_root,
                image_ref=record["image_ref"],
                version=record["tag"],
                commit=repo_commit(self.system, self.repo_root),
                settings=self.store.settings(),
                environ=self.system.environ(),
            )
            with log_path.open("a", encoding="utf-8") as log:
                log.write("$ " + " ".join(command) + "\n")
            env = dict(self.system.environ())
            # The Dockerfile relies on BuildKit (BUILDPLATFORM/TARGETARCH).
            env["DOCKER_BUILDKIT"] = "1"
            code = self.system.run_logged(command, log_path, cwd=self.repo_root, env=env, should_stop=should_stop)
            if code == 0:
                self.store.patch_build(build_id, status="succeeded", finished_at=now_iso())
                return True
            raise RuntimeError(f"docker build exited with code {code}")
        except Exception as exc:  # noqa: BLE001 - every failure ends the build as failed
            try:  # Best effort: the log may be what failed.
                log_path.parent.mkdir(parents=True, exist_ok=True)
                with log_path.open("a", encoding="utf-8") as log:
                    log.write(f"ERROR: {exc}\n")
            except OSError:
                pass
            self.fail_build(record, exc)
            return False


class BuildConflict(RuntimeError):
    pass
