"""Publish a CI dashboard to OSS and link it from the Actions summary."""

from __future__ import annotations

import os
from pathlib import Path
from urllib.parse import urlsplit


BUCKET = "firmware-agent"
PREFIX = "benchmark/daily/"


def publish_dashboard(bucket, reports_dir: Path, run_id: str) -> str:
    key_prefix = f"{PREFIX}{run_id}/"
    data = (reports_dir / "dashboard-data.json").read_bytes()
    html = (reports_dir / "dashboard.html").read_bytes()
    cache_control = "no-cache, max-age=0, must-revalidate"
    bucket.put_object(key_prefix + "dashboard-data.json", data, headers={
        "Content-Type": "application/json",
        "Cache-Control": cache_control,
    })
    dashboard_key = key_prefix + "dashboard.html"
    bucket.put_object(dashboard_key, html, headers={
        "Content-Type": "text/html; charset=utf-8",
        "Content-Disposition": "inline",
        "Cache-Control": cache_control,
    })
    return dashboard_key


def main() -> None:
    import oss2

    key = os.environ.get("OSS_ACCESS_KEY_ID")
    secret = os.environ.get("OSS_ACCESS_KEY_SECRET")
    if not key or not secret:
        raise SystemExit("Configure OSS_ACCESS_KEY_ID and OSS_ACCESS_KEY_SECRET")
    bucket = oss2.Bucket(
        oss2.AuthV4(key, secret), "https://oss-cn-hongkong.aliyuncs.com", BUCKET,
        region="cn-hongkong", connect_timeout=20,
    )
    run_id = f"{os.environ['GITHUB_RUN_ID']}-{os.environ['GITHUB_RUN_ATTEMPT']}"
    try:
        dashboard_key = publish_dashboard(bucket, Path.cwd(), run_id)
    except (OSError, oss2.exceptions.OssError) as exc:
        raise SystemExit(f"Daily benchmark OSS upload failed: {exc}") from exc

    base = os.environ.get("BENCHMARK_REPORT_BASE_URL", "").strip().rstrip("/")
    url = urlsplit(base)
    with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a", encoding="utf-8") as summary:
        if url.scheme == "https" and url.hostname and not (url.username or url.query or url.fragment):
            summary.write(f"\n[Open daily benchmark dashboard]({base}/{dashboard_key})\n")
        summary.write(f"\nPublished dashboard to `oss://{BUCKET}/{dashboard_key}`.\n")


if __name__ == "__main__":
    main()
