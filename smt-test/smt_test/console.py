"""RV1106 debug console over a serial port.

The RV1106 debug UART is the FIQ debugger console (ttyFIQ0, 115200 8N1) with
a login getty. This module turns it into something a program can drive:

- a reader thread keeps a cleaned copy of everything received (ANSI escape
  sequences and carriage returns removed), writes the raw bytes to a
  transcript and hands every complete line to a callback;
- ``wait_for`` waits for a pattern in the text received after a mark;
- ``run`` executes one shell command and returns its exit status and output,
  using begin/end markers that the shell prints, so the command echo and
  kernel messages around it do not matter.

The FIQ console feeds typed input through a 1 KiB ring buffer, so text is
written in small pieces and long data is sent as separate commands.
"""
import codecs
import re
import threading
import time

BAUD = 115200
WRITE_PIECE = 128
FIQ_DEBUGGER_MAGIC = "fiq"
WRITE_GAP_S = 0.004

# What the board suites print when they wait for the operator
# (scripts/board/board_hw_common.sh prompt_enter and ask_yes_no).
OPERATOR_PROMPT = re.compile(r"(?:Press Enter when ready\.\.\. |\[y/n\] )$")
PROMPT_QUIET_S = 0.3

# CSI, OSC, charset selection and single-character escapes.
ANSI = re.compile(r"\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[()][0-9A-Za-z]|[=>78DEHMc])")
# A trailing, still incomplete escape sequence is kept for the next chunk.
ANSI_PARTIAL = re.compile(r"\x1b(?:\[[0-9;?]*[ -/]*|\][^\x07\x1b]*|[()])?$")


def clean(text):
    """Remove terminal escape sequences, carriage returns and other controls."""
    text = ANSI.sub("", text)
    text = text.replace("\r\n", "\n").replace("\r", "")
    return "".join(ch for ch in text if ch == "\n" or ch == "\t" or ord(ch) >= 32)


class ConsoleClosed(Exception):
    pass


class Console:
    def __init__(self, transport, transcript=None, on_line=None):
        self._transport = transport
        self._transcript = transcript
        self._on_line = on_line
        self._decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
        self._pending = ""
        self._partial_line = ""
        self._text = ""
        self._cond = threading.Condition()
        self._closed = False
        self._error = None
        self._command_id = 0
        self.line_end = None  # see run_stream
        self.last_rx = time.monotonic()
        self.rx_bytes = 0
        self._reader = threading.Thread(target=self._read_loop, name="rv-console", daemon=True)
        self._reader.start()

    # ------------------------------------------------------------ receiving

    def _read_loop(self):
        try:
            while not self._closed:
                data = self._transport.read(4096)
                if data:
                    self._receive(data)
        except Exception as exc:  # the port went away
            with self._cond:
                self._error = exc
                self._cond.notify_all()

    def _receive(self, data):
        if self._transcript:
            self._transcript.write(data)
            self._transcript.flush()
        text = self._pending + self._decoder.decode(data)
        partial = ANSI_PARTIAL.search(text)
        if partial:
            self._pending = text[partial.start():]
            text = text[:partial.start()]
        else:
            self._pending = ""
        text = clean(text)
        lines = []
        with self._cond:
            self._text += text
            self.last_rx = time.monotonic()
            self.rx_bytes += len(data)
            self._partial_line += text
            if "\n" in self._partial_line:
                *lines, self._partial_line = self._partial_line.split("\n")
            self._cond.notify_all()
        if self._on_line:
            for line in lines:
                self._on_line(line)

    def feed(self, data):
        """Process received bytes directly (tests and transports without a reader)."""
        self._receive(data)

    # ------------------------------------------------------------ waiting

    def mark(self):
        with self._cond:
            return len(self._text)

    def text(self, since=0):
        with self._cond:
            return self._text[since:]

    def tail(self, chars=400):
        with self._cond:
            return self._text[-chars:]

    def wait_for(self, pattern, since, timeout, cancelled=None):
        """Return the first match of pattern in the text received after since."""
        regex = re.compile(pattern) if isinstance(pattern, str) else pattern
        deadline = time.monotonic() + timeout
        with self._cond:
            while True:
                match = regex.search(self._text, since)
                if match:
                    return match
                if self._error is not None:
                    raise ConsoleClosed(f"serial port error: {self._error}")
                if cancelled is not None and cancelled():
                    raise ConsoleClosed("cancelled")
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError(f"no {regex.pattern!r} within {timeout:.0f} s")
                self._cond.wait(min(remaining, 0.25))

    def wait_quiet(self, quiet_s, timeout):
        """Wait until nothing has been received for quiet_s seconds."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if time.monotonic() - self.last_rx >= quiet_s:
                return True
            time.sleep(0.05)
        return False

    # ------------------------------------------------------------ sending

    def write(self, text):
        # The RV1106 FIQ debugger watches the debug UART for these three
        # bytes in a row (rk_fiq_debugger.c debug_getc) and then takes the
        # console away from Linux; every later command would time out.
        if FIQ_DEBUGGER_MAGIC in text:
            raise ValueError(f"refusing to type {FIQ_DEBUGGER_MAGIC!r} on the RV1106 console: "
                             "it switches the console into the FIQ debugger")
        data = text.encode("utf-8")
        for start in range(0, len(data), WRITE_PIECE):
            self._transport.write(data[start:start + WRITE_PIECE])
            time.sleep(WRITE_GAP_S)

    def run(self, command, timeout=30, cancelled=None):
        """Run one command in the logged-in shell; return (exit status, output)."""
        rc, lines = self.run_stream(command, None, timeout, timeout, cancelled)
        return rc, "\n".join(lines)

    def run_stream(self, command, on_line, inactivity_s, total_s, cancelled=None, on_silence=None,
                   on_prompt=None):
        """Run a command, calling on_line for each output line as it arrives.

        While on_line runs, line_end is the text position just after its line
        (text received later may already follow it).

        on_silence, if given, is called about once a second with the seconds
        since the last received byte while the command runs.

        on_prompt, if given, is called with the unfinished last line when the
        command waits at an operator prompt (OPERATOR_PROMPT); the text it
        returns is typed as the answer, None types nothing. The time spent in
        on_prompt counts towards neither timeout.

        The shell prints SMTB_<n> before and SMTE_<n>_<status> after the
        command. The markers are built by printf from separate words, so the
        echoed command line never matches them.
        """
        self._command_id += 1
        n = self._command_id
        begin = re.compile(rf"SMTB_{n}(?!\d)")
        end = re.compile(rf"SMTE_{n}_(\d+)")
        since = self.mark()
        self.write(f"printf '%s_%s\\n' SMTB {n}; {command}; printf '\\n%s_%s_%s\\n' SMTE {n} $?\r")
        started = time.monotonic()
        position = since
        inside = False
        lines = []
        last_silence_call = started
        answered = -1  # text position of the last prompt answered
        paused = 0.0
        resumed = started
        while True:
            with self._cond:
                text = self._text
                complete = text.rfind("\n", position) + 1
                chunk = text[position:complete] if complete > position else ""
                line_end = position
                if chunk:
                    position = complete
                error = self._error
            for line in chunk.split("\n")[:-1] if chunk else []:
                line_end += len(line) + 1
                if not inside:
                    inside = bool(begin.search(line))
                    continue
                match = end.search(line)
                if match:
                    if lines and lines[-1] == "":
                        lines.pop()  # printed by the end marker's leading newline
                    return int(match.group(1)), lines
                if on_line and lines and lines[-1] == "":
                    on_line("")  # a blank line is passed on once it is not the last one
                lines.append(line)
                if on_line and line:
                    self.line_end = line_end
                    on_line(line)
            if error is not None:
                raise ConsoleClosed(f"serial port error: {error}")
            if cancelled is not None and cancelled():
                self.write("\x03")
                raise ConsoleClosed("cancelled")
            if inside and on_prompt is not None and position != answered and \
                    time.monotonic() - self.last_rx >= PROMPT_QUIET_S:
                with self._cond:
                    partial = self._text[position:]
                if "\n" not in partial and OPERATOR_PROMPT.search(partial):
                    answered = position
                    asked = time.monotonic()
                    answer = on_prompt(partial.strip())
                    resumed = time.monotonic()
                    paused += resumed - asked
                    if answer is not None:
                        self.write(answer + "\r")
                    continue
            now = time.monotonic()
            if now - started - paused > total_s:
                self.write("\x03")
                raise TimeoutError(f"command did not finish within {total_s:.0f} s")
            if inside and now - max(self.last_rx, resumed) > inactivity_s:
                self.write("\x03")
                raise TimeoutError(f"no output for {inactivity_s:.0f} s")
            if inside and on_silence is not None and now - last_silence_call >= 1:
                last_silence_call = now
                on_silence(now - max(self.last_rx, resumed))
            if not inside and now - started > min(inactivity_s, 20):
                raise TimeoutError("the shell did not start the command (no begin marker)")
            with self._cond:
                if len(self._text) <= position:
                    self._cond.wait(0.2)

    def close(self):
        self._closed = True
        try:
            self._transport.close()
        except Exception:
            pass
        self._reader.join(timeout=2)


WRITE_TIMEOUT_S = 2


class SerialTransport:
    """pyserial port with DTR/RTS held inactive, so opening it resets nothing."""

    def __init__(self, port, baudrate=BAUD):
        import serial  # imported here so the rest of the module needs no pyserial

        self._timeout_error = serial.SerialTimeoutException
        self._serial = serial.Serial()
        self._serial.port = port
        self._serial.baudrate = baudrate
        self._serial.timeout = 0.2
        self._serial.write_timeout = WRITE_TIMEOUT_S  # a hung adapter raises instead of blocking the run
        self._serial.dtr = False
        self._serial.rts = False
        self._serial.open()

    def read(self, size):
        return self._serial.read(size)

    def write(self, data):
        # Writing and draining share one 2 s budget. Wait for the bytes to
        # leave like flush() does, but polled: flush() drains through
        # tcdrain() on POSIX, which has no timeout.
        deadline = time.monotonic() + WRITE_TIMEOUT_S
        self._serial.write(data)
        while self._serial.out_waiting:
            if time.monotonic() > deadline:
                raise self._timeout_error(f"serial output not drained within {WRITE_TIMEOUT_S} s")
            time.sleep(0.005)

    def close(self):
        self._serial.close()
