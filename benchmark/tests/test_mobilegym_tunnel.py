"""Exercise the Actions tunnel supervisor without a remote host or any credentials."""

import os
import subprocess
import time
from pathlib import Path


def wait_until(predicate):
    deadline = time.monotonic() + 12
    while not predicate():
        assert time.monotonic() < deadline, "tunnel did not reach expected state"
        time.sleep(0.1)


def test_tunnel_reconnects_on_same_port_and_stops(tmp_path):
    script = Path(__file__).parents[1] / "ci/mobilegym_tunnel.sh"
    trace = tmp_path / "forwards"
    output = tmp_path / "outputs"
    # The real SSH process holds a control socket until the connection dies.
    for name, contents in {
        "ssh-agent": """import os,socket,time
sock=socket.socket(socket.AF_UNIX)
sock.bind(os.environ["SSH_AUTH_SOCK"])
time.sleep(30)
""",
        "ssh-add": """import sys
if "-L" in sys.argv: print("test public key")
else: sys.stdin.read()
""",
        "ssh": """import os,socket,sys,time
from pathlib import Path
args=sys.argv
sock=socket.socket(socket.AF_UNIX)
sock.bind(args[args.index("-S")+1])
with open(os.environ["TRACE"], "a") as file:
    print(args[args.index("-L")+1],file=file)
while not Path("disconnect").exists():
    time.sleep(.05)
Path("disconnect").unlink()
""",
        "curl": "print('ok')",
    }.items():
        tool = tmp_path / name
        tool.write_text("#!/usr/bin/env python3\n" + contents)
        tool.chmod(0o700)
    env = dict(os.environ, PATH=f"{tmp_path}:{os.environ['PATH']}", GITHUB_OUTPUT=str(output),
               TRACE=str(trace), MOBILEGYM_SSH_KEY="placeholder", MOBILEGYM_SSH_KNOWN_HOSTS="test ssh-ed25519 mock")
    subprocess.run(["bash", str(script)], check=True, env=env, capture_output=True, timeout=15)
    fields = dict(row.split("=", 1) for row in output.read_text().splitlines())
    stop = Path(fields["stop"])
    try:
        (stop.parent / "disconnect").touch()
        wait_until(lambda: len(trace.read_text().splitlines()) >= 2)
        first, second = trace.read_text().splitlines()
        assert first == second and fields["url"].removeprefix("http://") in second
    finally:
        stop.touch()
        wait_until(lambda: not stop.parent.exists())
