"""Start the SMT test station: python -m smt_test [--port N] [--no-browser]."""
import argparse
import os
import sys
import threading
import webbrowser

from .server import serve

STOP_WAIT_S = 120  # bootx container removal alone may take 30 s + 30 s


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

    server, station = serve(args.port)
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
        # os._exit() below kills the run thread where it stands: let a running step stop
        # first, so that it removes the bootx container, restores the rails and writes
        # the report.
        station.stop()
        thread = station.thread
        if thread is not None and thread.is_alive():
            print("Stopping the current run...")
            try:
                thread.join(STOP_WAIT_S)
            except KeyboardInterrupt:
                pass
        sys.stdout.flush()
        # Skip interpreter teardown: hidapi's finalizers can crash at exit.
        os._exit(0)


if __name__ == "__main__":
    main()
