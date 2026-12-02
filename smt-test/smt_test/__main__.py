"""Start the SMT test station: python -m smt_test [--port N] [--no-browser]."""
import argparse
import os
import sys
import threading
import webbrowser

from .server import serve


def main():
    parser = argparse.ArgumentParser(description="Aico Link SMT board test station")
    parser.add_argument("--port", type=int, default=0, help="HTTP port on 127.0.0.1 (default: any free port)")
    parser.add_argument("--no-browser", action="store_true", help="do not open the page in a browser")
    args = parser.parse_args()

    missing = []
    for module in ("serial", "pyocd"):
        try:
            __import__(module)
        except ImportError:
            missing.append(module)
    if missing:
        print("missing Python packages: " + ", ".join(missing)
              + " (start the station with start-smt-test.command, which installs them)", file=sys.stderr)

    server, _ = serve(args.port)
    url = f"http://127.0.0.1:{server.server_address[1]}/"
    print(f"Aico Link SMT test station: {url}")
    print("Close this window or press Ctrl-C to stop it.")
    if not args.no_browser:
        threading.Timer(0.5, webbrowser.open, (url,)).start()
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
        sys.stdout.flush()
        # Skip interpreter teardown: hidapi's finalizers can crash at exit.
        os._exit(0)


if __name__ == "__main__":
    main()
