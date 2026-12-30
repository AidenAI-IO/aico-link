#!/usr/bin/env python3
"""Behaviour tests for the PDF skill's script, run against real Poppler tools."""

from __future__ import annotations

import contextlib
import importlib.util
import io
import os
import re
import struct
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "src/agent/config/skills/pdf/scripts/pdf.py"
FIXTURES = ROOT / "benchmark/suites/pdf/fixtures"
# Set by generate_fixtures.py for salary_plan.pdf.
PASSWORD = "benchmark-only"


# The skill directory is packaged as is, so importing must not add a cache to it.
sys.dont_write_bytecode = True


def load_script():
    spec = importlib.util.spec_from_file_location("pdf_skill", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def make_pdf(path: Path, pages: list[list[str]], *, rotate: int = 0, outline: list[tuple[str, int]] = ()) -> Path:
    """Write a minimal PDF with one Helvetica line per string and optional (title, page) bookmarks."""
    objects = ["<< /Type /Catalog /Pages 2 0 R >>", "", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"]
    kids = []
    for lines in pages:
        text = "".join(f"1 0 0 1 50 {740 - 14 * i} Tm ({line}) Tj\n" for i, line in enumerate(lines))
        stream = f"BT /F1 10 Tf\n{text}ET"
        objects.append(f"<< /Length {len(stream)} >>\nstream\n{stream}\nendstream")
        objects.append(
            f"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 600 800] /Rotate {rotate} "
            f"/Resources << /Font << /F1 3 0 R >> >> /Contents {len(objects)} 0 R >>"
        )
        kids.append(f"{len(objects)} 0 R")
    if outline:
        root = len(objects) + 1
        last = root + len(outline)
        objects[0] = f"<< /Type /Catalog /Pages 2 0 R /Outlines {root} 0 R >>"
        objects.append(f"<< /Type /Outlines /First {root + 1} 0 R /Last {last} 0 R /Count {len(outline)} >>")
        for number, (title, page) in enumerate(outline, root + 1):
            links = f"/Prev {number - 1} 0 R " if number > root + 1 else ""
            links += f"/Next {number + 1} 0 R " if number < last else ""
            objects.append(f"<< /Title ({title}) /Parent {root} 0 R {links}/Dest [{kids[page - 1]} /Fit] >>")
    objects[1] = f"<< /Type /Pages /Kids [{' '.join(kids)}] /Count {len(kids)} >>"
    out = "%PDF-1.4\n"
    offsets = []
    for number, body in enumerate(objects, 1):
        offsets.append(len(out))
        out += f"{number} 0 obj\n{body}\nendobj\n"
    xref = len(out)
    out += f"xref\n0 {len(objects) + 1}\n0000000000 65535 f \n"
    out += "".join(f"{offset:010d} 00000 n \n" for offset in offsets)
    out += f"trailer << /Size {len(objects) + 1} /Root 1 0 R >>\nstartxref\n{xref}\n%%EOF\n"
    path.write_text(out, encoding="latin-1")
    return path


def png_size(path: str) -> tuple[int, int]:
    return struct.unpack(">II", Path(path).read_bytes()[16:24])


def fits_inline(output: str) -> bool:
    """Whether the Agent shows a tool result whole (tool_result_policy.go).

    Larger results are cut to a preview, losing text and the continuation.
    """
    cjk = len(re.findall(r"[\u1100-\u11ff\u3040-\u30ff\u3400-\u9fff\ua960-\ua97f\uac00-\ud7ff]", output))
    size = len(output.encode())
    return size <= 8 * 1024 and cjk + (size - 3 * cjk + 3) // 4 <= 2000


class PDFSkillTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.dir = Path(temp.name)

    def cli(self, *args, env=None):
        return subprocess.run(
            [sys.executable, str(SCRIPT), *map(str, args)],
            capture_output=True, encoding="utf-8", env=env, timeout=60,
        )

    def ok(self, *args):
        result = self.cli(*args)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout

    def in_process(self, *args, **constants):
        """Run with smaller limits, returning (exit code, stdout, stderr)."""
        module = load_script()
        out, err = io.StringIO(), io.StringIO()
        with mock.patch.multiple(module, **constants), \
                contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = module.main([str(arg) for arg in args])
        return code, out.getvalue(), err.getvalue()

    def render(self, *args):
        out = self.ok("render", *args)
        path = re.search(r"^image: (/tmp/\S+)$", out, re.M).group(1)
        self.addCleanup(Path(path).unlink, missing_ok=True)
        return path, out

    # search

    def test_search_covers_every_page_and_keeps_page_numbers_after_blank_pages(self):
        pages = [["filler"]] * 60
        pages[1] = []
        pages[54] = ["Rated load 42 kg"]
        out = self.ok("search", make_pdf(self.dir / "a.pdf", pages), "rated LOAD", "torque")
        self.assertIn("complete: true", out)
        self.assertIn("searched: pages 1-60 of 60", out)
        self.assertIn('"rated LOAD": pages 55', out)
        self.assertIn('"torque": no match', out)
        self.assertIn("Rated load 42 kg", out)
        self.assertRegex(out, r"pages without text: 2\b")

    def test_search_matches_across_line_breaks_and_hyphenation(self):
        path = make_pdf(self.dir / "a.pdf", [["maximum operating", "temperature and over-", "voltage limits"]])
        out = self.ok("search", path, "operating temperature", "overvoltage")
        self.assertNotIn("no match", out)

    def test_search_chinese_text(self):
        text = self.ok("read", FIXTURES / "regional_report_zh.pdf", "--pages", "1-3")
        term = re.search(r"[\u4e00-\u9fff]{4}", text).group(0)
        self.assertRegex(self.ok("search", FIXTURES / "regional_report_zh.pdf", term), r"pages \d")

    def test_search_reports_an_unfinished_search_with_the_next_page(self):
        path = make_pdf(self.dir / "a.pdf", [["filler"]] * 4)
        module = load_script()
        real = module.page_texts

        def slow_after_first(pdf, first, last, mode):
            if first > 2:
                raise module.OutOfTime
            return real(pdf, first, last, mode)

        out = io.StringIO()
        with mock.patch.multiple(module, SEARCH_BATCH=2, page_texts=slow_after_first), \
                contextlib.redirect_stdout(out):
            self.assertEqual(module.main(["search", str(path), "torque"]), 0)
        self.assertIn("complete: false", out.getvalue())
        self.assertIn("--pages 3-4", out.getvalue())

    def test_partial_range_is_not_reported_as_a_complete_search(self):
        path = make_pdf(self.dir / "a.pdf", [["filler"]] * 4)
        self.assertIn("complete: false", self.ok("search", path, "torque", "--pages", "1-2"))

    def test_search_output_is_bounded(self):
        path = make_pdf(self.dir / "a.pdf", [["needle " + "x" * 60]] * 300)
        out = self.ok("search", path, "needle")
        self.assertTrue(fits_inline(out))
        self.assertIn('"needle": pages 1-300', out)

    def test_search_output_is_bounded_for_many_terms_with_scattered_hits(self):
        terms = [f"{'needle' * 12}{i}" for i in range(10)]
        path = make_pdf(self.dir / "a.pdf", [terms if page % 2 else [] for page in range(300)])
        out = self.ok("search", path, *terms)
        self.assertTrue(fits_inline(out))
        self.assertIn("complete: true", out)

    def test_following_cut_page_lists_finds_every_hit(self):
        terms = [f"needle{letter}" for letter in "abcdefghij"]
        path = make_pdf(self.dir / "a.pdf", [terms if page % 2 else ["filler"] for page in range(300)])
        args, found = [], set()
        for _ in range(10):
            out = self.ok("search", path, *args, *terms)
            self.assertTrue(fits_inline(out))
            listed = re.search(r'"needlea": pages ([\d, ]+)', out).group(1)
            found |= {int(page) for page in re.findall(r"\d+", listed)}
            more = re.search(r"page lists cut.*(--pages) (\S+)\)", out)
            if not more:
                break
            self.assertNotIn("the page lists above include them", out)
            args = list(more.groups())
        self.assertEqual(found, set(range(2, 301, 2)))

    def test_search_accepts_terms_that_start_with_a_dash(self):
        path = make_pdf(self.dir / "a.pdf", [["Storage -40 C"], ["filler"]])
        self.assertIn('"-40 C": pages 1', self.ok("search", path, "--", "-40 C"))
        self.assertIn('"-40": pages 1', self.ok("search", path, "--pages", "1", "--", "-40", "torque"))

    def test_search_accepts_a_page_list(self):
        path = make_pdf(self.dir / "a.pdf", [[f"needle{page}"] for page in range(1, 7)])
        out = self.ok("search", path, "needle", "--pages", "1-2,5")
        self.assertIn("searched: pages 1-2, 5 of 6", out)
        self.assertIn('"needle": pages 1-2, 5', out)
        self.assertIn("complete: false", out)

    def test_search_includes_the_full_text_of_pages_found_by_a_rare_term(self):
        pages = [["common filler"] for _ in range(30)]
        pages[11] = ["common table", "Limit 3.30 A (1)", *["row"] * 20, "(1) Revision B: 3.65 A"]
        out = self.ok("search", make_pdf(self.dir / "a.pdf", pages), "limit", "common")
        self.assertIn("(1) Revision B: 3.65 A", out)
        self.assertEqual(re.findall(r"^p\.(\d+) \(lines", out, re.M), ["12"])
        # Other pages still get an excerpt; page 12 does not need one.
        self.assertRegex(out, r'(?m)^p\.1 "common"')
        self.assertNotRegex(out, r'(?m)^p\.12 "')

    def test_search_never_cuts_an_included_page(self):
        path = make_pdf(self.dir / "a.pdf", [["needle", *["x" * 90] * 50, "last line"]] * 3)
        out = self.ok("search", path, "needle")
        self.assertTrue(fits_inline(out))
        self.assertEqual(out.count("last line"), len(re.findall(r"^p\.\d+ \(lines", out, re.M)))
        self.assertIn('"needle": pages 1-3', out)
        for page in (1, 2, 3):
            self.assertRegex(out, rf"(?m)^p\.{page} ")

    def test_search_concludes_only_when_the_whole_document_was_searched(self):
        text = make_pdf(self.dir / "text.pdf", [["filler"]] * 3)
        scan = make_pdf(self.dir / "scan.pdf", [["filler"], [], ["filler"]])
        self.assertIn("not found:", self.ok("search", text, "torque"))
        self.assertRegex(self.ok("search", scan, "torque"), r"not found:.*without text")
        self.assertNotIn("not found:", self.ok("search", text, "torque", "--pages", "1-2"))
        self.assertNotIn("not found:", self.ok("search", text, "filler"))

    def test_search_accepts_many_terms_and_ignores_case_duplicates(self):
        path = make_pdf(self.dir / "a.pdf", [["needle29"]])
        out = self.ok("search", path, "Torque", "torque", *[f"needle{i}" for i in range(30)])
        self.assertIn('"needle29": pages 1', out)
        self.assertEqual(out.lower().count('"torque": no match'), 1)

    def test_search_names_terms_it_had_no_room_for(self):
        path = make_pdf(self.dir / "a.pdf", [["filler"]])
        terms = [f"{i:03d}" + "x" * 70 for i in range(100)]
        out = self.ok("search", path, *terms)
        self.assertTrue(fits_inline(out))
        searched = out.count(": no match")
        self.assertGreater(searched, 10)
        self.assertIn(f"terms not searched: {100 - searched}, starting with \"{terms[searched]}\"", out)

    # read

    def test_read_without_pages_starts_with_an_overview(self):
        path = make_pdf(self.dir / "a.pdf", [["one"], [], ["three"]], outline=[("Intro", 1), ("Limits & notes", 3)])
        out = self.ok("read", path)
        self.assertIn("(3 pages)", out)
        self.assertRegex(out, r"pages without text: 2\b")
        self.assertRegex(out, r"(?m)^ *Intro, p\.1$")
        self.assertRegex(out, r"(?m)^ *Limits & notes, p\.3$")
        self.assertRegex(out, r"(?s)p\.1 \(lines.*one.*p\.3 \(lines.*three")

    def test_overview_of_a_long_document_is_bounded_and_continues(self):
        outline = [(f"Chapter {page} " + "x" * 60, page) for page in range(1, 201)]
        path = make_pdf(self.dir / "a.pdf", [["word " * 18] * 40 if page % 2 else [] for page in range(200)], outline=outline)
        out = self.ok("read", path)
        self.assertTrue(fits_inline(out))
        self.assertIn("more entries", out)
        self.assertRegex(out, r"continue with: --pages \d+-200 --from-line \d+")

    def test_overview_scan_that_runs_out_of_time_still_reads(self):
        path = make_pdf(self.dir / "a.pdf", [["one"], ["two"]])
        module = load_script()
        real = module.page_texts

        def slow_scan(pdf, first, last, mode):
            if mode == "flow":
                raise module.OutOfTime
            return real(pdf, first, last, mode)

        out = io.StringIO()
        with mock.patch.object(module, "page_texts", slow_scan), contextlib.redirect_stdout(out):
            self.assertEqual(module.main(["read", str(path)]), 0)
        self.assertIn("two", out.getvalue())
        self.assertIn("not checked for text: 1-2", out.getvalue())

    def test_pages_past_the_end_are_dropped_with_a_note(self):
        path = make_pdf(self.dir / "a.pdf", [["one"], ["two"], ["three"]])
        out = self.ok("read", path, "--pages", "2-10")
        self.assertEqual(re.findall(r"^p\.(\d)", out, re.M), ["2", "3"])
        self.assertIn("the file ends at page 3", out)
        out = self.ok("search", path, "three", "--pages", "1-10")
        self.assertIn("the file ends at page 3", out)
        self.assertIn("complete: true", out)

    def test_read_labels_pages_including_blank_ones(self):
        path = make_pdf(self.dir / "a.pdf", [["one"], [], ["three"]])
        out = self.ok("read", path, "--pages", "1-3")
        self.assertRegex(out, r"(?s)p\.1 .*one.*p\.2 .*\[no text.*p\.3 .*three")

    def test_following_the_continuation_reads_every_line_once(self):
        lines = [[f"p{page}line{i:02d}" for i in range(40)] for page in range(3)]
        path = make_pdf(self.dir / "a.pdf", lines)
        for mode in ("layout", "flow", "tsv"):
            with self.subTest(mode=mode):
                args = ["read", str(path), "--pages", "1-3", "--mode", mode]
                seen = []
                for _ in range(80):
                    code, out, err = self.in_process(*args, TEXT_BUDGET=300)
                    self.assertEqual(code, 0, err)
                    self.assertLess(len(out.encode()), 1000)
                    self.assertEqual("\t" in out, mode == "tsv")
                    seen += re.findall(r"p\dline\d\d", out)
                    more = re.search(r"continue with: (.*)\]", out)
                    if not more:
                        break
                    args = ["read", str(path), *more.group(1).split()]
                self.assertEqual(seen, sum(lines, []))

    def test_a_full_read_fits_in_a_tool_result(self):
        for name, line in (("latin", "word " * 18), ("dense", "x" * 90)):
            with self.subTest(name=name):
                path = make_pdf(self.dir / f"{name}.pdf", [[line] * 45] * 4)
                out = self.ok("read", path, "--pages", "1-4")
                self.assertIn("continue with:", out)
                self.assertTrue(fits_inline(out))
        module = load_script()
        # The Agent counts each of these as a whole token.
        for char in "温あア가\u1100\u11a8\ua960\ud7b0":
            self.assertGreaterEqual(module.cost(char), 4, hex(ord(char)))

    def test_read_accepts_a_page_list_and_continues_it(self):
        path = make_pdf(self.dir / "a.pdf", [[f"page{page}"] * 3 for page in range(1, 8)])
        out = self.ok("read", path, "--pages", "2-3,6")
        self.assertEqual(re.findall(r"^p\.(\d)", out, re.M), ["2", "3", "6"])
        code, out, _ = self.in_process("read", path, "--pages", "2-3,6", TEXT_BUDGET=60)
        self.assertEqual(code, 0)
        self.assertIn("--pages 3,6 --from-line", out)

    def test_long_lines_split_without_breaking_characters(self):
        module = load_script()
        text = "温度a" * 2000
        parts = module.wrap_line(text, 100)
        self.assertEqual("".join(parts), text)
        self.assertTrue(all(len(part.encode()) <= 100 for part in parts))

    def test_tsv_mode_returns_word_boxes(self):
        path = make_pdf(self.dir / "a.pdf", [["Hello"]])
        out = self.ok("read", path, "--pages", "1", "--mode", "tsv")
        self.assertRegex(out, r"left\ttop\twidth\theight\ttext")
        self.assertRegex(out, r"[\d.]+\t[\d.]+\t[\d.]+\t[\d.]+\tHello")

    def test_tsv_mode_splits_words_too_long_for_a_tool_result(self):
        word = "x" * 9000
        path = make_pdf(self.dir / "a.pdf", [["Hello"]])
        module = load_script()
        row = "\t".join(["5", *["1"] * 5, "10", "20", "30", "40", "100", word])
        with mock.patch.object(module, "page_texts", lambda *_: [row]):
            args, seen = [], ""
            for _ in range(10):
                out = io.StringIO()
                with contextlib.redirect_stdout(out):
                    self.assertEqual(module.main(["read", str(path), "--pages", "1", "--mode", "tsv", *args]), 0)
                self.assertTrue(fits_inline(out.getvalue()))
                seen += "".join(re.findall(r"x{5,}", out.getvalue()))
                more = re.search(r"(--from-line) (\d+)\]", out.getvalue())
                if not more:
                    break
                args = list(more.groups())
        self.assertEqual(seen, word)

    # render

    def test_render_reports_a_readable_image(self):
        path, out = self.render(FIXTURES / "nameplate_photo.pdf", "--page", "1", "--png")
        width, height = png_size(path)
        self.assertEqual(max(width, height), 1280)
        self.assertIn(f"size: {width}x{height}", out)

    def test_crop_uses_preview_coordinates(self):
        for rotate in (0, 90):
            with self.subTest(rotate=rotate):
                pdf = make_pdf(self.dir / f"r{rotate}.pdf", [["x"]], rotate=rotate)
                path, _ = self.render(pdf, "--page", "1", "--png")
                width, height = png_size(path)
                # The far corner is inside the page only if the script and
                # Poppler agree on the preview size.
                crop, out = self.render(pdf, "--page", "1", "--png", "--crop", f"{width - 320},{height - 160},320,160")
                self.assertEqual(png_size(crop), (1280, 640))
                self.assertIn("4x", out)

    def test_crop_outside_the_page_is_rejected(self):
        result = self.cli("render", make_pdf(self.dir / "a.pdf", [["x"]]), "--page", "1", "--crop", "5000,0,10,10")
        self.assertEqual(result.returncode, 1)
        self.assertIn("960x1280", result.stderr)

    def test_failed_render_leaves_no_file_and_old_images_expire(self):
        images = self.dir / "images"
        images.mkdir(mode=0o700)
        old, fresh = images / "old.jpg", images / "fresh.jpg"
        for file in (old, fresh):
            file.write_bytes(b"x")
        os.utime(old, (time.time() - 7200,) * 2)
        path = make_pdf(self.dir / "a.pdf", [["x"]])
        module = load_script()
        real = module.run

        def failing(args):
            if args[0] != "pdftoppm":
                return real(args)
            Path(args[-1] + ".jpg").write_bytes(b"partial")
            raise module.PDFError("boom")

        with mock.patch.multiple(module, IMAGE_DIR=str(images), run=failing), \
                contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(module.main(["render", str(path), "--page", "1"]), 1)
        self.assertEqual([file.name for file in images.iterdir()], ["fresh.jpg"])

    # errors and input handling

    def test_unusual_file_names_are_plain_data(self):
        for name in ("it's $(touch pwned) *.pdf", "-f 1.pdf", '合同 "终稿".pdf'):
            with self.subTest(name=name):
                path = make_pdf(self.dir / name, [["hello"]])
                self.assertIn("hello", self.ok("read", path, "--pages", "1"))

    def test_encrypted_file_asks_for_an_unlocked_copy(self):
        for args in (["search", "x"], ["read", "--pages", "1"], ["render", "--page", "1"]):
            with self.subTest(command=args[0]):
                result = self.cli(args[0], FIXTURES / "salary_plan.pdf", *args[1:])
                self.assertEqual(result.returncode, 1)
                self.assertIn("password-protected", result.stderr)
                self.assertIn("unlocked copy", result.stderr)

    def test_password_from_the_user_opens_the_file(self):
        path = FIXTURES / "salary_plan.pdf"
        self.assertRegex(self.ok("read", path, "--password", PASSWORD), r"p\.1 \(lines")
        self.assertIn("complete: true", self.ok("search", path, "x", "--password", PASSWORD))
        self.render(path, "--page", "1", "--password", PASSWORD)

    def test_wrong_password_is_reported_as_such(self):
        result = self.cli("read", FIXTURES / "salary_plan.pdf", "--password", "wrong")
        self.assertEqual(result.returncode, 1)
        self.assertIn("password was not accepted", result.stderr)

    def test_page_out_of_range_names_the_page_count(self):
        path = make_pdf(self.dir / "a.pdf", [["x"]] * 3)
        for args in (["read", path, "--pages", "4"], ["render", path, "--page", "0"], ["search", path, "x", "--pages", "5-9"]):
            with self.subTest(command=args[0]):
                result = self.cli(*args)
                self.assertEqual(result.returncode, 1)
                self.assertIn("3 pages", result.stderr)

    def test_missing_file_and_missing_poppler_are_distinct(self):
        self.assertIn("not found", self.cli("read", self.dir / "no.pdf", "--pages", "1").stderr)
        path = make_pdf(self.dir / "a.pdf", [["x"]])
        result = self.cli("read", path, "--pages", "1", env={"PATH": str(self.dir)})
        self.assertEqual(result.returncode, 1)
        self.assertIn("poppler-utils", result.stderr)

    def test_not_a_pdf(self):
        path = self.dir / "a.pdf"
        path.write_text("hello")
        result = self.cli("read", path, "--pages", "1")
        self.assertEqual(result.returncode, 1)
        self.assertNotIn("Traceback", result.stderr)


if __name__ == "__main__":
    unittest.main()
