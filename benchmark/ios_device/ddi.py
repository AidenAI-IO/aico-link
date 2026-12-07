"""Download/cache DDI files without opening a device connection.

Run in a child process so setup can cancel blocking dependency downloads.
"""
from __future__ import annotations

import argparse
import json


def download(kind):
    from pymobiledevice3.common import get_home_folder

    from .provision import DeviceLease

    # DDI caches are shared by phones. Serialize Aico downloads and leave a
    # marker so a terminated child cannot make a partial cache look complete.
    try:
        lease = DeviceLease("ddi-download-" + kind)
        lease.__enter__()
    except ValueError as exc:
        raise RuntimeError("Another Aico DDI download is running. Retry when it finishes.") from exc
    try:
        cache = get_home_folder() / ("Xcode_iOS_DDI_Cryptex" if kind == "cryptex" else "Xcode_iOS_DDI_Personalized")
        cache.mkdir(parents=True, exist_ok=True)
        incomplete = cache / ".aico-download-incomplete"
        if incomplete.exists():
            # The dependency uses this manifest as its cache-complete check.
            (cache / "BuildManifest.plist").unlink(missing_ok=True)
        incomplete.touch()
        if kind == "cryptex":
            from pymobiledevice3.services.cryptexd import fetch_cryptex_ddi

            result = str(fetch_cryptex_ddi())
        else:
            from pymobiledevice3.services.mobile_image_mounter import fetch_personalized_ddi

            result = [str(path) for path in fetch_personalized_ddi()]
        incomplete.unlink()
        return result
    finally:
        lease.__exit__(None, None, None)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("kind", choices=("personalized", "cryptex"))
    args = parser.parse_args(argv)
    print(json.dumps(download(args.kind)), flush=True)


if __name__ == "__main__":
    main()
