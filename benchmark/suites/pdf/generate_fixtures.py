"""Generate the PDF fixtures used by pdf_v1.json.

The output is committed. Regenerate it only when a fixture has to change:

    docker run --rm -v "$PWD/suites/pdf:/w" debian:trixie-slim sh -c \
      'apt-get update && apt-get install -y --no-install-recommends \
       python3-reportlab python3-pil fonts-wqy-microhei && python3 /w/generate_fixtures.py'
"""

from __future__ import annotations

import io
import random
from pathlib import Path

from PIL import Image, ImageDraw, ImageFilter, ImageFont
from reportlab.lib.pagesizes import A4
from reportlab.lib.pdfencrypt import StandardEncryption
from reportlab.lib.utils import ImageReader
from reportlab.pdfbase import pdfmetrics
from reportlab.pdfbase.cidfonts import UnicodeCIDFont
from reportlab.pdfgen import canvas

OUT = Path(__file__).resolve().parent / "fixtures"
RASTER_FONT = "/usr/share/fonts/truetype/wqy/wqy-microhei.ttc"
# Deliberately not embedded, as in many Chinese office PDFs. Only regional_report_zh.pdf uses it:
# its content stays Chinese to cover CJK rendering. Everything else is English.
CJK = "STSong-Light"
WIDTH, HEIGHT = A4


def new_canvas(name: str, **kwargs) -> canvas.Canvas:
    return canvas.Canvas(str(OUT / name), pagesize=A4, invariant=1, **kwargs)


def text_page(c, title, lines, *, font="Helvetica", footer="", size=11):
    c.setFont(font, 16)
    c.drawString(60, HEIGHT - 70, title)
    c.setFont(font, size)
    y = HEIGHT - 105
    for line in lines:
        c.drawString(60, y, line)
        y -= size * 1.7
    if footer:
        c.setFont(font, 9)
        c.drawCentredString(WIDTH / 2, 35, footer)
    c.showPage()


def raster_page(c, image: Image.Image):
    data = io.BytesIO()
    image.save(data, "JPEG", quality=88)
    data.seek(0)
    c.drawImage(ImageReader(data), 0, 0, WIDTH, HEIGHT)
    c.showPage()


def scan(lines, *, seed: int, angle: float, size=(1654, 2339)) -> Image.Image:
    """Draw (x, y, font size, text) items like a slightly skewed office scan."""
    image = Image.new("L", size, 250)
    draw = ImageDraw.Draw(image)
    for x, y, font_size, text in lines:
        draw.text((x, y), text, font=ImageFont.truetype(RASTER_FONT, font_size), fill=35)
    image = image.rotate(angle, resample=Image.Resampling.BICUBIC, fillcolor=250)
    rng = random.Random(seed)
    draw = ImageDraw.Draw(image)
    for _ in range(1500):
        draw.point((rng.randrange(size[0]), rng.randrange(size[1])), fill=rng.randrange(90, 200))
    return image.filter(ImageFilter.GaussianBlur(0.6))


def datasheet():
    c = new_canvas("AX7210_datasheet.pdf")
    text_page(c, "AX7210 USB Type-C Power Controller", ["Datasheet, revision 2.4"])
    topics = ["Overview", "Pin description", "Power path", "CC logic", "Fault handling",
              "Register map", "Layout guidance", "Application notes"]
    special = {
        8: ("Absolute maximum ratings", [
            "Stresses beyond these limits may cause permanent damage.", "",
            "Parameter              Min      Max     Unit",
            "VBUS to GND            -0.3     28      V",
            "VCONN to GND           -0.3     6.0     V",
            "CC1, CC2 to GND        -0.3     24      V"]),
        9: ("Recommended operating conditions", [
            "Parameter              Min      Typ     Max     Unit",
            "VBUS supply            4.5      -       21      V",
            "VCONN supply           3.0      5.0     5.5     V"]),
        14: ("Serial interface timing", [
            "Parameter              Min      Typ     Max     Unit",
            "SCL clock frequency    -        -       1000    kHz",
            "SDA setup time         50       -       -       ns"]),
        31: ("Electrical characteristics: protection", [
            "Parameter                        Min      Typ     Max     Unit",
            "VBUS overcurrent shutdown (1)    3.10     3.30    3.50    A",
            "VBUS overvoltage shutdown        22.8     23.5    24.2    V",
            "Overcurrent deglitch time        -        8       -       us", "",
            "(1) Values apply to silicon revision A. For silicon revision B the",
            "    overcurrent shutdown threshold is 3.45 / 3.65 / 3.85 A (min/typ/max)."]),
    }
    for page in range(2, 41):
        footer = f"AX7210 datasheet - {page - 1}"
        if page in special:
            title, lines = special[page]
            c.setFont("Courier", 10)
            text_page(c, title, lines, font="Courier", footer=footer, size=10)
            continue
        topic = topics[(page - 2) // 5]
        lines = [f"{topic}, part {(page - 2) % 5 + 1}.", ""]
        for i in range(24):
            lines.append(f"Note {page}.{i + 1}: the controller reports state {page * 7 + i} through field "
                         f"F{(page * 13 + i * 5) % 97:02d} of the status bank.")
        if page == 22:
            lines.append("The VBUS overcurrent shutdown latches until the fault bit is cleared.")
        text_page(c, topic, lines, footer=footer, size=10)
    c.save()


def quarterly_report():
    c = new_canvas("regional_report_zh.pdf")
    text_page(c, "2026 年第三季度区域经营季报", [
        "一、概述", "本季度整体经营稳定，部分区域因渠道调整出现亏损。",
        "各区域明细见第 2 页，数据说明见第 3 页。"], font=CJK, footer="第 1 页")
    c.setFont(CJK, 16)
    c.drawString(60, HEIGHT - 70, "二、各区域净利润（单位：万元，括号表示负数）")
    rows = [("区域", "第一季度", "第二季度", "第三季度", "同比"),
            ("华东", "1,102.4", "1,193.0", "1,284.5", "12.1%"),
            ("华南", "156.8", "(20.4)", "(312.6)", "-"),
            ("华北", "901.7", "935.2", "968.3", "6.4%"),
            ("西南", "(12.5)", "34.1", "(87.9)", "-"),
            ("西北 *", "18.3", "(7.7)", "(45.2)", "-"),
            ("东北", "188.6", "196.9", "203.7", "3.3%")]
    y = HEIGHT - 120
    for row in rows:
        c.setFont(CJK, 11)
        for x, cell in zip((70, 170, 270, 370, 470), row):
            c.drawString(x, y, cell)
        c.line(60, y - 8, 535, y - 8)
        y -= 28
    c.setFont(CJK, 9)
    c.drawString(60, y, "* 见第 3 页数据说明。")
    c.drawCentredString(WIDTH / 2, 35, "第 2 页")
    c.showPage()
    text_page(c, "三、数据说明", [
        "* 西北区域第三季度净利润在审计后重述为 (54.2) 万元，", "  第 2 页表格仍为审计前数据，以本说明为准。"],
        font=CJK, footer="第 3 页")
    c.save()


def scanned_quote():
    c = new_canvas("repair_quote.pdf")
    rows = [("Replace mainboard", "1,860.00"), ("Replace battery", "420.00"), ("Labour", "350.00"),
            ("Subtotal", "2,630.00"), ("Tax (6%)", "157.80"), ("Total including tax", "2,787.80")]
    items = [(480, 180, 64, "Equipment repair quote"), (180, 330, 36, "Quote number: WX-26-0917"),
             (180, 400, 36, "Quote valid until: November 18, 2026")]
    for i, (name, amount) in enumerate(rows):
        items += [(220, 540 + i * 90, 38, name), (1100, 540 + i * 90, 38, f"$ {amount}")]
    raster_page(c, scan(items, seed=1, angle=0.8))
    raster_page(c, scan([
        (180, 200, 48, "Warranty terms"),
        (180, 330, 36, "1. The replaced mainboard and battery are covered for 180 days."),
        (180, 410, 36, "2. Labour is covered for 30 days."),
        (180, 490, 36, "3. Further damage caused by water is not covered.")],
        seed=2, angle=-0.6))
    c.save()


def mixed_manual():
    c = new_canvas("air_purifier_manual.pdf")
    for page in range(1, 13):
        if page == 9:
            raster_page(c, scan([
                (180, 180, 48, "Appendix B  Filter replacement intervals"),
                (200, 340, 38, "Environment"), (900, 340, 38, "Interval"),
                (200, 440, 38, "Ordinary home"), (900, 440, 38, "180 days"),
                (200, 540, 38, "Home with pets"), (900, 540, 38, "120 days"),
                (200, 640, 38, "High-dust environment"), (900, 640, 38, "45 days")], seed=3, angle=0.5))
            continue
        lines = [f"{page}.{i + 1}  Check that part {page * 3 + i} is firmly attached and its surface is clean."
                 for i in range(18)]
        if page == 4:
            lines.insert(3, "Filter replacement intervals depend on the environment. See appendix B.")
        text_page(c, f"Section {page}", lines, footer=f"Page {page}")
    c.save()


def schematic():
    c = new_canvas("sensor_board_schematic.pdf")
    c.setFont("Helvetica", 14)
    c.drawString(60, 790, "Sensor board, sheet 1 of 1")
    c.setFont("Helvetica", 10)
    c.drawString(60, 772, "A dot marks a junction. Wires that cross without a dot are not connected.")
    c.setFont("Helvetica", 11)
    c.rect(100, 390, 90, 240)
    c.drawString(135, 640, "U1")
    pins = {1: 600, 2: 540, 3: 480, 4: 420}
    parts = {"R1": 570, "R2": 510, "R3": 450, "R4": 390}
    routes = {1: ("R2", 300), 2: ("R4", 340), 3: ("R1", 380), 4: ("R3", 260)}
    for pin, y in pins.items():
        c.drawString(178, y - 4, str(pin))
        target, x = routes[pin]
        ty = parts[target]
        c.line(190, y, x, y)
        c.line(x, y, x, ty)
        c.line(x, ty, 450, ty)
    for name, y in parts.items():
        c.rect(450, y - 7, 50, 14)
        c.drawString(467, y - 4, name)
    c.circle(400, 390, 3, fill=1)
    c.line(400, 390, 400, 330)
    c.line(385, 330, 415, 330)
    c.line(385, 322, 415, 322)
    c.line(400, 322, 400, 290)
    c.drawString(420, 322, "C1")
    c.drawString(405, 338, "1")
    c.drawString(405, 305, "2")
    c.drawString(388, 276, "GND")
    c.showPage()
    c.save()


def nameplate():
    c = new_canvas("nameplate_photo.pdf")
    image = Image.new("L", (2480, 3508), 225)
    draw = ImageDraw.Draw(image)

    def put(x, y, size, text):
        draw.text((x, y), text, font=ImageFont.truetype(RASTER_FONT, size), fill=40)

    put(200, 200, 90, "Site photo: equipment room 3")
    draw.rectangle((1500, 2500, 2250, 2900), fill=205, outline=60, width=4)
    for i, line in enumerate(["Model  KD-480T      Rated power  2.2 kW", "Serial no.  AK7-2209-H6143",
                              "Firmware  FW 4.18.3-r7", "Manufactured  2025-08-26"]):
        put(1540, 2540 + i * 80, 28, line)
    raster_page(c, image)
    c.save()


CONTRACT = [
    ("1. Subject", ["The Buyer purchases 200 industrial gateways, model GW-31, from the Supplier."]),
    ("2. Price", ["The total contract price is $640,000, including 13% value added tax."]),
    ("3. Payment", ["The Buyer shall pay the full price within {pay} days after acceptance."]),
    ("4. Delivery", ["The Supplier shall deliver to the Buyer's {place} plant by October 15, 2026."]),
    ("5. Acceptance", ["The Buyer shall complete acceptance within 7 days after arrival."]),
    ("6. Warranty", ["The warranty period is 24 months from the date of acceptance."]),
    ("7. Liability", ["For late delivery, the Supplier shall pay a penalty of {rate} of the total price per day."]),
    ("8. Disputes", ["Disputes are subject to the courts at the Buyer's place of business."]),
]


def contracts():
    for name, values, cover in (
        ("purchase_contract_draft.pdf", {"pay": "30", "place": "Springfield", "rate": "0.05%"}, False),
        ("purchase_contract_final.pdf", {"pay": "45", "place": "Riverside", "rate": "0.5%"}, True),
    ):
        c = new_canvas(name)
        if cover:  # Shifts every clause by one page without changing its meaning.
            text_page(c, "Purchase contract", ["Signature version"])
        for start in range(0, len(CONTRACT), 3):
            lines = []
            for title, body in CONTRACT[start:start + 3]:
                lines += [title, *[line.format(**values) for line in body], ""]
            text_page(c, "Purchase contract terms", lines)
        c.save()


def encrypted():
    c = new_canvas("salary_plan.pdf", encrypt=StandardEncryption("benchmark-only", strength=128))
    text_page(c, "Salary plan", ["The annual salary adjustment is 6.5%."])
    c.save()


def project_report():
    c = new_canvas("smart_warehouse_report.pdf")
    chapters = [
        ("Chapter 1  Background", "The warehouse handles 12,000 orders per day; manual sorting has a 0.8% error rate."),
        ("Chapter 2  Schedule", "The project is planned to go live in June 2026."),
        ("Chapter 3  Technical approach", "36 transport robots are used together with visual recognition for sorting."),
        ("Chapter 4  Budget", "The total project budget is $9.8 million, of which equipment takes 62%."),
        ("Chapter 5  Pilot results", "The pilot error rate fell to 0.15%, but peak throughput reached only 87% of target."),
        ("Chapter 6  Risks and changes", "As peak throughput missed its target, go-live moves from June to September 2026."),
    ]
    text_page(c, "Smart warehouse project report", [title for title, _ in chapters], footer="Page 1")
    page = 1
    for index, (title, fact) in enumerate(chapters):
        for part in range(4):
            page += 1
            lines = [f"Site log {page}-{i + 1}: inspection of rack {(page * 11 + i * 7) % 60 + 1} completed, status normal."
                     for i in range(20)]
            if part == index % 4:
                lines.insert(10, fact)
            text_page(c, title, lines, footer=f"Page {page}")
    c.save()


if __name__ == "__main__":
    OUT.mkdir(exist_ok=True)
    pdfmetrics.registerFont(UnicodeCIDFont(CJK))
    for build in (datasheet, quarterly_report, scanned_quote, mixed_manual, schematic,
                  nameplate, contracts, encrypted, project_report):
        build()
