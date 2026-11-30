from pathlib import Path
from unittest.mock import Mock

from ci.publish_dashboard_oss import publish_dashboard


def test_publishes_only_dashboard_files(tmp_path: Path) -> None:
    (tmp_path / "dashboard.html").write_bytes(b"<html>benchmark</html>")
    (tmp_path / "dashboard-data.json").write_bytes(b'{"scores": []}')
    (tmp_path / "trace.json").write_bytes(b"{}")
    bucket = Mock(spec_set=["put_object"])

    dashboard_key = publish_dashboard(bucket, tmp_path, "123-2")

    uploads = bucket.put_object.call_args_list
    prefix = "benchmark/daily/123-2/"
    assert [upload.args for upload in uploads] == [
        (prefix + "dashboard-data.json", (tmp_path / "dashboard-data.json").read_bytes()),
        (dashboard_key, (tmp_path / "dashboard.html").read_bytes()),
    ]
    assert dashboard_key == prefix + "dashboard.html"
    assert uploads[-1].kwargs["headers"]["Content-Disposition"] == "inline"
