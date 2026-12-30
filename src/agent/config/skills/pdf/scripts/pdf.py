#!/usr/bin/env python3
"""Search, read and render local PDFs with Poppler, within fixed output limits.

  pdf.py read   FILE [--pages A-B,C] [--mode layout|flow|tsv] [--from-line N]
  pdf.py search FILE TERM [TERM ...] [--pages A-B,C]
  pdf.py render FILE --page N [--crop X,Y,W,H] [--png]

Every command takes --password for a file whose password the user has given.
Pages are 1-based positions in the file. Exit code 1 means the request could
not be carried out; the reason is on stderr.
"""

from __future__ import annotations

import argparse
import contextlib
import html
import math
import os
import re
import shutil
import stat
import subprocess
import sys
import time
import unicodedata
import uuid

# The shell tool stops a command after 30 seconds by default. Finish earlier so
# partial results and the way to continue are still reported.
TIME_LIMIT = 24.0
# Output per call, as measured by cost(). The Agent cuts a tool result over 8 KB
# or 2,000 estimated tokens down to a preview, which loses text and the way to
# continue (tool_result_policy.go). The rest is room for headers.
TEXT_BUDGET = 7_000
MAX_LINE = 2_000
MAX_TERM = 80
# Room for the search terms, which are repeated in the output.
TERMS_BUDGET = 2_400
SEARCH_BATCH = 25
# A term on at most this many pages is specific enough to include their text.
RARE_PAGES = 3
OUTLINE_BUDGET = 1_200
# Limit for each step of the overview, so that time is left to read.
SCAN_TIME = 8.0
SNIPPET_CONTEXT = 80

# read_image only opens files under /tmp and /share.
IMAGE_DIR = "/tmp/aico-pdf"
IMAGE_MAX_AGE = 3600
IMAGE_EDGE = 1280
MAX_ZOOM = 8

CJK = r"[\u1100-\u11ff\u2e80-\u9fff\ua960-\ua97f\uac00-\ud7ff\uf900-\ufaff\uff00-\uffef]"

deadline = math.inf


class PDFError(Exception):
    """A problem to report to the caller."""


class OutOfTime(PDFError):
    def __init__(self):
        super().__init__("Poppler ran out of time; request fewer pages")


@contextlib.contextmanager
def time_limit(seconds: float):
    """Give the enclosed work less time than the command has left."""
    global deadline
    previous = deadline
    deadline = min(previous, time.monotonic() + seconds)
    try:
        yield
    finally:
        deadline = previous


def cost(text: str) -> int:
    """Size in bytes, or in quarter tokens for CJK text, whichever is larger."""
    return sum(4 if re.match(CJK, char) else len(char.encode()) for char in text)


def run(args: list[str]) -> str:
    """Run a Poppler tool and return its output."""
    if shutil.which(args[0]) is None:
        raise PDFError(f"{args[0]} is missing (package poppler-utils)")
    try:
        result = subprocess.run(
            args, capture_output=True, stdin=subprocess.DEVNULL,
            env={**os.environ, "LC_ALL": "C"},
            timeout=None if deadline == math.inf else max(0.1, deadline - time.monotonic()),
        )
    except subprocess.TimeoutExpired:
        raise OutOfTime from None
    if result.returncode != 0:
        message = result.stderr.decode("utf-8", "replace").strip()
        if "Incorrect password" in message:
            if "-upw" in args:
                raise PDFError("the password was not accepted. Stop here and ask the user to check it")
            raise PDFError("the file is password-protected. Stop here and ask the user for the password "
                           "or an unlocked copy")
        reason = message.splitlines()[-1] if message else f"exit code {result.returncode}"
        raise PDFError(f"{args[0]} failed: {reason}")
    return result.stdout.decode("utf-8", "replace")


class PDF:
    def __init__(self, path: str, password: str | None = None):
        # An absolute path also keeps names starting with "-" from being options.
        self.path = os.path.abspath(path)
        self.name = os.path.basename(path)
        if not os.path.isfile(self.path):
            raise PDFError(f"file not found: {path}")
        # The user may not know which of the two passwords they have.
        self.password = ["-opw", password, "-upw", password] if password else []
        match = re.search(r"^Pages:\s+(\d+)", self.run("pdfinfo"), re.M)
        if not match or int(match.group(1)) < 1:
            raise PDFError("the file has no readable pages")
        self.pages = int(match.group(1))

    def run(self, tool: str, *options: str, output: tuple[str, ...] = ()) -> str:
        """Run a Poppler tool on this file."""
        return run([tool, *self.password, *options, self.path, *output])

    def parse_pages(self, value: str | None) -> list[int]:
        """Return the pages named by "A-B,C" in order, or every page.

        Ranges that run past the end are cut, since the caller may not know
        the page count yet.
        """
        if value is None:
            return list(range(1, self.pages + 1))
        pages: set[int] = set()
        for part in value.replace(" ", "").split(","):
            match = re.fullmatch(r"(\d+)(?:-(\d+))?", part)
            if not match:
                raise PDFError(f"invalid pages {value!r}; use for example 3, 3-5 or 3-5,8")
            first = int(match.group(1))
            last = int(match.group(2) or first)
            if not 1 <= first <= last or first > self.pages:
                raise PDFError(f"pages {part} are invalid; the file has {self.pages} pages")
            if last > self.pages:
                print(f"note: {part} was cut; the file ends at page {self.pages}")
            pages.update(range(first, min(last, self.pages) + 1))
        return sorted(pages)

    def preview_size(self, page: int) -> tuple[int, int]:
        """Size of the uncropped image, as pdftoppm computes it."""
        info = self.run("pdfinfo", "-f", str(page), "-l", str(page))
        size = re.search(r"^Page\s+\d+ size:\s+([\d.]+) x ([\d.]+)", info, re.M)
        if not size:
            raise PDFError(f"cannot determine the size of page {page}")
        width, height = float(size.group(1)), float(size.group(2))
        rotation = re.search(r"^Page\s+\d+ rot:\s+(\d+)", info, re.M)
        if rotation and int(rotation.group(1)) % 180 == 90:
            width, height = height, width
        scale = IMAGE_EDGE / max(width, height)
        return (min(IMAGE_EDGE, math.ceil(width * scale)), min(IMAGE_EDGE, math.ceil(height * scale)))

    def outline(self) -> list[str]:
        """Return the bookmarks as indented "title, p.N" lines."""
        # The outline covers the whole file even if one page is converted.
        xml = self.run("pdftohtml", "-xml", "-i", "-stdout", "-f", "1", "-l", "1")
        _, found, xml = xml.partition("\n<outline>")
        lines = []
        depth = 0
        for tag, page, title in re.findall(r'(</?outline>)|<item(?: page="(\d+)")?>(.*?)</item>', xml if found else "", re.S):
            if tag:
                depth += 1 if tag == "<outline>" else -1
            else:
                title = " ".join(html.unescape(title).split())
                lines.append("  " * depth + title + (f", p.{page}" if page else ""))
        return lines


def page_texts(pdf: PDF, first: int, last: int, mode: str) -> list[str]:
    """Return the text of each page in the range, one entry per page."""
    flags = {"layout": ["-layout"], "flow": [], "tsv": ["-tsv"]}[mode]
    out = pdf.run("pdftotext", "-enc", "UTF-8", *flags, "-f", str(first), "-l", str(last), output=("-",))
    if first == last:
        return [out.replace("\f", "")]
    # Every page ends with a form feed, so blank pages keep their position.
    pages = out.split("\f")[:-1]
    if len(pages) != last - first + 1:
        return [page_texts(pdf, page, page, mode)[0] for page in range(first, last + 1)]
    return pages


def cut_page_list(pages: list[int], limit: float = math.inf) -> tuple[str, int | None]:
    """Format [1, 2, 3, 7] as "1-3, 7".

    Also return the first page left out because of the limit, if any. At least
    one range is always included.
    """
    ranges: list[list[int]] = []
    for page in pages:
        if ranges and page == ranges[-1][1] + 1:
            ranges[-1][1] = page
        else:
            ranges.append([page, page])
    out = ""
    for index, (first, last) in enumerate(ranges):
        item = str(first) if first == last else f"{first}-{last}"
        if out and len(out) + len(item) > limit:
            return f"{out} and {len(ranges) - index} more ranges", first
        out += f", {item}" if out else item
    return out, None


def page_list(pages: list[int], limit: float = math.inf) -> str:
    return cut_page_list(pages, limit)[0]


def page_argument(pages: list[int]) -> str:
    return page_list(pages).replace(" ", "")


# search


def normalize(text: str) -> str:
    """Undo line wrapping and width variants that would hide a match."""
    text = unicodedata.normalize("NFKC", text)
    text = re.sub(r"\s+", " ", text).strip()
    return re.sub(rf"(?<={CJK}) (?={CJK})", "", text)


def find_term(term: str, raw: str) -> str | None:
    """Return the text around the first match on a page."""
    pattern = re.compile(re.escape(normalize(term)), re.I)
    # A hyphen at a line end is either a word break or part of the word.
    for text in (raw, re.sub(r"(?<=\w)[-\u00ad\u2010]\s*\n\s*", "", raw), re.sub(r"(?<=\w-)\s*\n\s*", "", raw)):
        text = normalize(text)
        match = pattern.search(text)
        if match:
            start, end = max(0, match.start() - SNIPPET_CONTEXT), match.end() + SNIPPET_CONTEXT
            return ("..." if start else "") + text[start:end] + ("..." if end < len(text) else "")
    return None


def batches(pages: list[int]) -> list[tuple[int, int]]:
    """Group consecutive pages into ranges of at most SEARCH_BATCH."""
    ranges: list[tuple[int, int]] = []
    for page in pages:
        if ranges and page == ranges[-1][1] + 1 and page - ranges[-1][0] < SEARCH_BATCH:
            ranges[-1] = (ranges[-1][0], page)
        else:
            ranges.append((page, page))
    return ranges


def select_terms(values: list[str]) -> tuple[list[str], list[str]]:
    """Drop duplicates and split the terms into those with room and the rest."""
    terms = list({normalize(term).casefold(): term for term in reversed(values) if normalize(term)}.values())[::-1]
    if not terms:
        raise PDFError("give at least one search term")
    if any(len(term) > MAX_TERM for term in terms):
        raise PDFError(f"use terms of up to {MAX_TERM} characters")
    room = TERMS_BUDGET
    for index, term in enumerate(terms):
        room -= cost(term) + len('"": no match\n')
        if room < 0:
            return terms[:index], terms[index:]
    return terms, []


def specific_pages(hits: dict[str, list[int]]) -> list[int]:
    """Return pages found by a rare term, those matching the most first."""
    score: dict[int, float] = {}
    for found in hits.values():
        for page in found:
            score[page] = score.get(page, 0) + 1 / len(found)
    rare = {page for found in hits.values() if len(found) <= RARE_PAGES for page in found}
    return sorted(rare, key=lambda page: (-score[page], page))


def search(args: argparse.Namespace) -> None:
    pdf = PDF(args.file, args.password)
    pages = pdf.parse_pages(args.pages)
    terms, skipped = select_terms(args.terms)

    hits: dict[str, list[int]] = {term: [] for term in terms}
    snippets: list[tuple[int, str]] = []
    no_text: list[int] = []
    done: list[int] = []
    for first, last in batches(pages):
        try:
            texts = page_texts(pdf, first, last, "flow")
        except OutOfTime:
            if not done:
                raise
            break
        for page, raw in enumerate(texts, first):
            done.append(page)
            if not raw.strip():
                no_text.append(page)
                continue
            for term in terms:
                snippet = find_term(term, raw)
                if snippet is not None:
                    hits[term].append(page)
                    snippets.append((page, f'p.{page} "{term}": {snippet}'))

    hit_lines = []
    cuts = []
    for term, found in hits.items():
        listed, cut = cut_page_list(found, 1500 // len(terms))
        hit_lines.append(f'"{term}": ' + (f"pages {listed}" if found else "no match"))
        if cut is not None:
            cuts.append(cut)

    complete = len(done) == pdf.pages
    lines = [f"file: {pdf.name}", f"searched: pages {page_list(done, 300)} of {pdf.pages}"]
    if complete:
        repeat = "repeat terms only to list later hits, as given below" if cuts else "do not repeat these terms"
        lines.append(f"complete: true (the whole document was searched; {repeat})")
    elif len(done) < len(pages):
        lines.append(f"complete: false (out of time; continue with: --pages {page_argument(pages[len(done):])})")
    else:
        lines.append("complete: false (only the requested pages were searched)")
    lines += hit_lines
    if cuts:
        later = page_argument([page for page in done if page >= min(cuts)])
        lines.append(f"page lists cut (if later hits matter, search the terms with more ranges again with: --pages {later})")
    if skipped:
        lines.append(f'terms not searched: {len(skipped)}, starting with "{skipped[0]}" (too many at once)')
    if no_text:
        lines.append(f"pages without text: {page_list(no_text, 300)} (not searchable; use render to look at them)")
    if complete and not all(hits.values()):
        where = "the text of this document"
        if no_text:
            where += "; only the pages without text could still have them"
        lines.append(f"not found: the terms with no match are not in {where}")
    print("\n".join(lines))

    room = TEXT_BUDGET - cost("\n".join(lines))
    shown: set[int] = set()
    specific = specific_pages(hits)
    for page in specific[:RARE_PAGES]:
        # Other pages found by a rare term must at least keep their excerpts.
        waiting = set(specific) - shown - {page}
        reserved = sum(cost(text) + 1 for other, text in snippets if other in waiting)
        try:
            text = page_lines(page_texts(pdf, page, page, "layout")[0], "layout")
        except OutOfTime:
            break
        block = "\n".join([f"\np.{page} (lines 1-{len(text)} of {len(text)}, the full page)", *text])
        if cost(block) + 1 > room - reserved:
            continue
        print(block)
        room -= cost(block) + 1
        shown.add(page)

    rest = [text for page, text in snippets if page not in shown]
    count = 0
    for snippet in rest:
        room -= cost(snippet) + 1
        if room < 0:
            break
        if count == 0:
            print("\nFirst match on each other page:" if shown else "\nFirst match on each page:")
        print(snippet)
        count += 1
    if count < len(rest):
        where = "" if cuts else "; the page lists above include them"
        print(f"[{len(rest) - count} more excerpts omitted{where}]")


# read


def wrap_line(line: str, limit: int) -> list[str]:
    """Split a line into parts of at most limit bytes, between characters."""
    data = line.encode()
    parts = []
    while len(data) > limit:
        cut = limit
        while data[cut] & 0xC0 == 0x80:
            cut -= 1
        parts.append(data[:cut].decode())
        data = data[cut:]
    return [*parts, data.decode()]


def page_lines(text: str, mode: str) -> list[str]:
    limit = min(MAX_LINE, TEXT_BUDGET)
    lines: list[str]
    if mode == "tsv":
        rows = [line.split("\t", 11) for line in text.splitlines()]
        # Level 5 rows are words; the others describe the page layout.
        words = ["\t".join(row[6:10] + row[11:]) for row in rows if len(row) == 12 and row[0] == "5"]
        lines = [part for word in words for part in wrap_line(word, limit)]
        return ["left\ttop\twidth\theight\ttext", *lines] if lines else []
    lines = []
    for line in text.split("\n"):
        line = line.rstrip()
        if line or (lines and lines[-1]):
            lines += wrap_line(line, limit)
    while lines and not lines[-1]:
        lines.pop()
    return lines


def overview(pdf: PDF) -> list[str]:
    """Describe the document: its bookmarks and the pages without text."""
    lines = []
    try:
        with time_limit(SCAN_TIME):
            outline = pdf.outline()
    except PDFError:
        outline = []  # Bookmarks are a convenience; the text is still readable.
    if outline:
        lines.append("outline:")
        room = OUTLINE_BUDGET
        for index, entry in enumerate(outline):
            room -= cost(entry) + 1
            if room < 0:
                lines.append(f"  [{len(outline) - index} more entries]")
                break
            lines.append(entry)
    no_text: list[int] = []
    checked = 0
    with contextlib.suppress(OutOfTime), time_limit(SCAN_TIME):
        for first, last in batches(list(range(1, pdf.pages + 1))):
            texts = page_texts(pdf, first, last, "flow")
            no_text += [page for page, text in enumerate(texts, first) if not text.strip()]
            checked = last
    if no_text:
        lines.append(f"pages without text: {page_list(no_text, 300)} (use render to look at them)")
    if checked < pdf.pages:
        lines.append(f"not checked for text: {page_list(list(range(checked + 1, pdf.pages + 1)))}")
    return lines


def read(args: argparse.Namespace) -> None:
    pdf = PDF(args.file, args.password)
    pages = pdf.parse_pages(args.pages)
    if args.from_line < 1:
        raise PDFError("--from-line starts at 1")
    print(f"file: {pdf.name} ({pdf.pages} pages)")
    used = 0
    if args.pages is None:
        for line in overview(pdf):
            print(line)
            used += cost(line) + 1
    start = args.from_line
    # Line numbers differ between modes, so a continuation must keep the mode.
    mode = "" if args.mode == "layout" else f"--mode {args.mode} "
    for index, page in enumerate(pages):
        resume = f"{mode}--pages {page_argument(pages[index:])} --from-line"
        try:
            lines = page_lines(page_texts(pdf, page, page, args.mode)[0], args.mode)
        except OutOfTime:
            if index == 0:
                raise
            print(f"\n[out of time; continue with: {resume} 1]")
            return
        if not lines:
            lines = ["[no text; use render to look at it]"]
        if start > len(lines):
            raise PDFError(f"page {page} has {len(lines)} lines")
        header = f"\np.{page} (lines {start}-{len(lines)} of {len(lines)})"
        used += cost(header) + 1
        chunk = []
        for line in lines[start - 1:]:
            size = cost(line) + 1
            # Always make progress, even if one line exceeds the budget.
            if used + size > TEXT_BUDGET and (chunk or index):
                break
            chunk.append(line)
            used += size
        end = start + len(chunk) - 1
        if chunk:
            print(f"\np.{page} (lines {start}-{end} of {len(lines)})")
            print("\n".join(chunk))
        if end < len(lines):
            print(f"\n[output limit; continue with: {resume} {end + 1}]")
            return
        start = 1


# render


def prepare_image_dir() -> None:
    """Create the private image directory and drop images from earlier work."""
    os.makedirs(IMAGE_DIR, mode=0o700, exist_ok=True)
    info = os.lstat(IMAGE_DIR)
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
        raise PDFError(f"{IMAGE_DIR} is not a directory owned by this user")
    for entry in os.scandir(IMAGE_DIR):
        try:
            if entry.is_file(follow_symlinks=False) and \
                    time.time() - entry.stat(follow_symlinks=False).st_mtime > IMAGE_MAX_AGE:
                os.unlink(entry.path)
        except FileNotFoundError:
            pass  # Another render removed it.


def parse_crop(value: str, width: int, height: int) -> tuple[int, int, int, int]:
    """Clip an x,y,w,h rectangle to the preview."""
    match = re.fullmatch(r"(\d+),(\d+),(\d+),(\d+)", value.replace(" ", ""))
    if not match:
        raise PDFError("--crop takes X,Y,W,H in pixels of the uncropped image")
    x, y, w, h = map(int, match.groups())
    w, h = min(w, width - x), min(h, height - y)
    if w < 1 or h < 1:
        raise PDFError(f"the crop is empty or outside the {width}x{height} page image")
    return x, y, w, h


def render(args: argparse.Namespace) -> None:
    pdf = PDF(args.file, args.password)
    if not 1 <= args.page <= pdf.pages:
        raise PDFError(f"page {args.page} does not exist; the file has {pdf.pages} pages")
    width, height = pdf.preview_size(args.page)
    page = str(args.page)
    # preview_size and viewers use the crop box, so render the same area.
    command = ["-f", page, "-l", page, "-singlefile", "-cropbox"]
    if args.crop:
        x, y, w, h = parse_crop(args.crop, width, height)
        edge = round(IMAGE_EDGE * min(MAX_ZOOM, IMAGE_EDGE / max(w, h)))
        zoom = edge / IMAGE_EDGE
        size = (min(IMAGE_EDGE, round(w * zoom)), min(IMAGE_EDGE, round(h * zoom)))
        command += ["-scale-to", str(edge), "-x", str(round(x * zoom)), "-y", str(round(y * zoom)),
                    "-W", str(size[0]), "-H", str(size[1])]
        note = f"crop: {x},{y},{w},{h} of the {width}x{height} page image, enlarged {zoom:.3g}x"
    else:
        size = (width, height)
        command += ["-scale-to", str(IMAGE_EDGE)]
        note = "crop: none; give --crop X,Y,W,H in pixels of this image to enlarge a region"
    command += ["-png"] if args.png else ["-jpeg", "-jpegopt", "quality=85"]

    prepare_image_dir()
    root = os.path.join(IMAGE_DIR, f"p{page}-{uuid.uuid4().hex[:12]}")
    image = root + (".png" if args.png else ".jpg")
    try:
        pdf.run("pdftoppm", *command, output=(root,))
        if not os.path.isfile(image) or os.path.getsize(image) == 0:
            raise PDFError(f"page {page} produced no image")
    except BaseException:
        if os.path.exists(image):
            os.unlink(image)
        raise
    print(f"file: {pdf.name}, page {page} of {pdf.pages}")
    print(f"image: {image}")
    print(f"size: {size[0]}x{size[1]}")
    print(note)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(prog="pdf.py", description="Search, read and render local PDFs.")
    commands = parser.add_subparsers(required=True, metavar="{search,read,render}")

    command = commands.add_parser("search", help="find pages containing any of the terms")
    command.add_argument("file")
    command.add_argument("terms", nargs="+", metavar="term", help="literal text; case and line breaks are ignored")
    command.add_argument("--pages", help="for example 3-5,8; default is the whole document")
    command.set_defaults(func=search)

    command = commands.add_parser("read", help="print the text of pages")
    command.add_argument("file")
    command.add_argument("--pages", help="for example 3, 3-5 or 3-5,8; default is an overview, then the text from page 1")
    command.add_argument("--mode", choices=("layout", "flow", "tsv"), default="layout",
                         help="layout keeps columns, flow follows reading order, tsv adds word positions")
    command.add_argument("--from-line", type=int, default=1, help="line of the first page to start at")
    command.set_defaults(func=read)

    command = commands.add_parser("render", help="save one page as an image for read_image")
    command.add_argument("file")
    command.add_argument("--page", type=int, required=True)
    command.add_argument("--crop", help="X,Y,W,H in pixels of the uncropped image")
    command.add_argument("--png", action="store_true", help="lossless, for fine line art")
    command.set_defaults(func=render)

    for command in commands.choices.values():
        command.add_argument("--password", help="only a password the user gave for this file")
    return parser


def main(argv: list[str] | None = None) -> int:
    global deadline
    args = build_parser().parse_args(argv)
    deadline = time.monotonic() + TIME_LIMIT
    try:
        args.func(args)
    except (PDFError, OSError) as error:
        print(f"error: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    # Document text must print whatever the locale is.
    sys.stdout.reconfigure(encoding="utf-8", errors="replace")
    sys.stderr.reconfigure(encoding="utf-8", errors="replace")
    sys.exit(main())
