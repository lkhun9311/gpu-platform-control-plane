#!/usr/bin/env python3
"""Draws the charts under results/*/charts/ from the values their records print.

Run from the repository root: python3 results/make_charts.py
Style follows the tech blog's figure kit: string-built SVG, purple palette, no black or gray lines,
before bars light with a thin border, after bars solid, pink only for worse values or emphasis.
Each value is copied from the record named in the comment above its chart; change the record, then this file.
"""
import math
import os

INK, MUTE, LINE, GRID, BG = "#18121d", "#7d5fa3", "#6b4a94", "#ece3f7", "#fffdfa"
BEFORE_FILL, BEFORE_LINE, AFTER, PINK = "#efe9fb", "#a58fe0", "#5b3fc4", "#d62976"
CAT1, CAT2 = "#6a4ce2", "#0f9b8e"
# The blog's series colours, used in this order: the first series takes the first colour in every chart of a page.
# They name a series and never say better or worse.
SERIES1, SERIES2 = "#ef99ad", "#7266bc"
FONT = "Pretendard,'Noto Sans KR',sans-serif"
ROOT = os.path.dirname(os.path.abspath(__file__))


def esc(s):
    return s.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def t(x, y, s, size=14, anchor="start", fill=INK, bold=False):
    w = ' font-weight="bold"' if bold else ""
    return f'<text x="{x:.1f}" y="{y:.1f}" font-size="{size}" text-anchor="{anchor}" fill="{fill}"{w}>{esc(s)}</text>'


def hline(x0, x1, y, color=GRID, width=1, dash=None):
    d = f' stroke-dasharray="{dash}"' if dash else ""
    return f'<line x1="{x0:.1f}" y1="{y:.1f}" x2="{x1:.1f}" y2="{y:.1f}" stroke="{color}" stroke-width="{width}"{d}/>'


def vline(x, y0, y1, color=GRID, width=1, dash=None):
    d = f' stroke-dasharray="{dash}"' if dash else ""
    return f'<line x1="{x:.1f}" y1="{y0:.1f}" x2="{x:.1f}" y2="{y1:.1f}" stroke="{color}" stroke-width="{width}"{d}/>'


def bar(x, y, h, style):
    if style == "before":
        return f'<rect x="{x:.1f}" y="{y:.1f}" width="38" height="{h:.1f}" fill="{BEFORE_FILL}" stroke="{BEFORE_LINE}" stroke-width="1.4"/>'
    return f'<rect x="{x:.1f}" y="{y:.1f}" width="38" height="{h:.1f}" fill="{style}"/>'


def key(x, y, style, label):
    if style == "dot":
        return f'<circle cx="{x + 10}" cy="{y - 5}" r="6" fill="{AFTER}"/>' + t(x + 24, y, label, 13)
    if style == "range":
        return (f'<rect x="{x}" y="{y - 10}" width="26" height="10" rx="5" fill="{BEFORE_FILL}" stroke="{BEFORE_LINE}"/>'
                + t(x + 32, y, label, 13))
    if style == "before":
        sw = f'<rect x="{x}" y="{y - 12}" width="20" height="14" fill="{BEFORE_FILL}" stroke="{BEFORE_LINE}" stroke-width="1.4"/>'
    else:
        sw = f'<rect x="{x}" y="{y - 12}" width="20" height="14" fill="{style}"/>'
    return sw + t(x + 26, y, label, 13)


def svg(w, h, title, desc, body):
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w} {h}" width="{w}" font-family="{FONT}" '
            f'font-size="14" fill="{INK}" role="img" aria-labelledby="t d">'
            f'<title id="t">{esc(title)}</title><desc id="d">{esc(desc)}</desc>'
            f'<rect width="{w}" height="{h}" fill="{BG}"/>' + "".join(body) + "</svg>\n")


def write(rel, text):
    path = os.path.join(ROOT, rel)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(text)


def yaxis_title(x, y, label):
    return f'<text transform="translate({x},{y:.1f}) rotate(-90)" text-anchor="middle" font-size="13" fill="{MUTE}">{esc(label)}</text>'


def columns(path, title, desc, groups, ymax, ticks, ylabel, legend, width=720, limit=None, under=None, fmt=None):
    """Vertical bars. groups: (x label, [(value, style, label text)]). under: (row label, [text per group])."""
    fmt = fmt or (lambda v: f"{v:,.0f}")
    x0, x1, top, bottom = 100, width - 100, 62, 262
    H = bottom + (78 if under else 50)
    y = lambda v: bottom - (bottom - top) * v / ymax
    b = []
    for tv in ticks:
        b.append(hline(x0, x1, y(tv)) + t(x0 - 8, y(tv) + 5, fmt(tv), 13, "end", MUTE))
    b.append(yaxis_title(30, (top + bottom) / 2, ylabel))
    if limit:
        lv, l1, l2 = limit
        b.append(hline(x0, x1, y(lv), BEFORE_LINE, 1.2, "3 4"))
        b.append(t(x1 + 8, y(lv) + 4, l1, 13, "start", INK, True) + t(x1 + 8, y(lv) + 22, l2, 13, "start", INK, True))
    gw = (x1 - x0) / len(groups)
    for i, (label, bars) in enumerate(groups):
        cx = x0 + gw * (i + 0.5)
        n = len(bars)
        left = cx - (38 * n + 4 * (n - 1)) / 2
        for j, (v, style, text) in enumerate(bars):
            bx = left + j * 42
            b.append(bar(bx, y(v), bottom - y(v), style))
            if text:
                b.append(t(bx + 19, y(v) - 7, text, 13, "middle", PINK if style == PINK else INK, True))
        b.append(t(cx, bottom + 22, label, 14, "middle", INK, True))
        if under and under[1][i]:
            b.append(t(cx, bottom + 46, under[1][i], 14, "middle", "#5b2a86", True))
    if under:
        b.append(t(x0 - 8, bottom + 46, under[0], 12, "end", MUTE))
    b.append(hline(x0, x1, bottom, LINE))
    lx = x0
    for style, name in legend:
        b.append(key(lx, 24, style, name))
        lx += 44 + 7.2 * len(name)
    write(path, svg(width, H, title, desc, b))


def ranges(path, title, desc, rows, xmin, xmax, ticks, xlabel, value_head, label_w=230, limit=None, fmt=None,
           range_head=None):
    """Horizontal min-max ranges with a median dot; the median, and optionally the range, printed on the right."""
    fmt = fmt or (lambda v: f"{v:g}")
    x0 = label_w
    x1 = 720 - (230 if range_head else 130)
    top, rowh = 58, 42
    bottom = top + rowh * len(rows)
    H = bottom + 50
    x = lambda v: x0 + (x1 - x0) * (v - xmin) / (xmax - xmin)
    b = [key(16, 22, "range", "min~max"), key(110, 22, "dot", "median")]
    for tv in ticks:
        b.append(vline(x(tv), top - 14, bottom) + t(x(tv), bottom + 18, fmt(tv), 12, "middle", MUTE))
    b.append(t((x0 + x1) / 2, bottom + 40, xlabel, 13, "middle", MUTE))
    b.append(t(x1 + 70, top - 20, value_head, 14, "middle", INK, True))
    if range_head:
        b.append(t(x1 + 170, top - 20, range_head, 14, "middle", INK, True))
    if limit:
        lv, ltext = limit
        b.append(vline(x(lv), top - 14, bottom, BEFORE_LINE, 1.2, "3 4"))
        b.append(t(x(lv), top - 20, ltext, 13, "middle", INK, True))
    for i, (label, med, lo, hi, text) in enumerate(rows):
        if range_head:
            b.append(t(x1 + 170, top + rowh * i + rowh / 2 + 5, f"{lo:g}~{hi:g}s", 14, "middle", MUTE))
        cy = top + rowh * i + rowh / 2
        b.append(t(16, cy + 5, label, 14))
        w = max(x(hi) - x(lo), 10)
        rx = (x(lo) + x(hi)) / 2 - w / 2
        b.append(f'<rect x="{rx:.1f}" y="{cy - 5:.1f}" width="{w:.1f}" height="10" rx="5" fill="{BEFORE_FILL}" stroke="{BEFORE_LINE}"/>')
        b.append(f'<circle cx="{x(med):.1f}" cy="{cy:.1f}" r="6" fill="{AFTER}"/>')
        b.append(t(x1 + 70, cy + 5, text, 14, "middle", INK, True))
    write(path, svg(720, H, title, desc, b))


def main():
    # docs/19_PROJECT_RECORD.md:91-92: medians of five p99 values, 174 ms alone and 3,998 ms shared, 23.0x.
    columns("2026-10-01-noisy-neighbor/charts/victim-ttft-p99.svg",
            "Victim TTFT p99, alone and sharing one engine",
            "Median of five repetitions per arm on one rented A10G: 174 ms alone, 3,998 ms sharing with one tenant, 23.0x.",
            [("alone", [(174, "before", "174")]), ("sharing with one tenant", [(3998, PINK, "3,998")])],
            4500, [0, 1000, 2000, 3000, 4000], "victim TTFT p99 (ms)",
            [("before", "alone on the engine"), (PINK, "one noisy tenant")], width=560,
            under=("shared / alone", ["", "23.0x"]))

    # hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md:16-18; ratios printed in the same lines.
    blocks = [("block 851", 1468.8, 410.8, "0.280"), ("block 852", 1515.3, 429.3, "0.283"),
              ("block 853", 1497.9, 456.8, "0.305")]
    columns("2026-10-21-holdcap-eks/charts/premium-ttft-p99.svg",
            "Premium TTFT p99 per block, Off and HoldCap",
            "EKS, one A10G, run 3. Off 1,468.8, 1,515.3 and 1,497.9 ms; HoldCap 410.8, 429.3 and 456.8 ms; ratio 0.280, 0.283, 0.305.",
            [(blk, [(off, "before", f"{off:,.1f}"), (hc, AFTER, f"{hc:,.1f}")]) for blk, off, hc, _ in blocks],
            1800, [0, 300, 600, 900, 1200, 1500, 1800], "premium TTFT p99 (ms)",
            [("before", "Off, priority by tier"), (AFTER, "HoldCap")],
            under=("HoldCap / Off", [r for *_, r in blocks]))

    # Same lines; the limit 0.85 is README.md:14.
    # The three ratios are drawn as one dot-and-range mark.
    write("2026-10-21-holdcap-eks/charts/premium-ratio.svg", ratio_strip(blocks))

    # docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md:452-453 (run 3); bound 2.8 s at :126.
    ranges("2026-11-01-gpu-fault-reaction/charts/detect-seconds.svg",
           "Detect time per fault type, median and min~max of five",
           "Run 3 on one A10G: Xid 79 median 1.634 s (1.213 to 1.999); ECC double-bit median 1.666 s (1.182 to 1.984); bound 2.8 s.",
           [("Xid 79", 1.634, 1.213, 1.999, "1.634s"), ("ECC double-bit", 1.666, 1.182, 1.984, "1.666s")],
           0, 3.0, [0, 0.5, 1.0, 1.5, 2.0, 2.5, 3.0], "fault value in DCGM to detection (s)", "median",
           label_w=170, limit=(2.8, "bound 2.8s"))

    # hack/distributed-restart-eks/2026-11-04-full/README.md:26-29.
    ranges("2026-11-04-distributed-restart-eks/charts/recovery-seconds.svg",
           "Recovery time per fault kind, median and range of two cases",
           "Medians 47.2, 37.7, 346.3 and 411.2 s; ranges 46.9-47.5, 37.4-37.9, 341.5-351.1 and 410.6-411.7 s.",
           [("rank process killed", 47.2, 46.9, 47.5, "47.2s"), ("DCGM GPU fault", 37.7, 37.4, 37.9, "37.7s"),
            ("instance terminated, spare", 346.3, 341.5, 351.1, "346.3s"),
            ("instance terminated, replacement", 411.2, 410.6, 411.7, "411.2s")],
           0, 450, [0, 100, 200, 300, 400], "time to recover (s)", "median", label_w=250, range_head="range")

    # hack/gateway-shared-ratelimit/2026-11-22-run2/README.md:41-47; the same in all three repetitions.
    columns("2026-11-22-gateway-shared-ratelimit/charts/admitted-requests.svg",
            "Requests admitted in 60 s, per arm",
            "kind, CPU stub. 64 with one replica, 192 with three replicas on per-Pod memory buckets, 64 with three replicas on Redis; bound 64.90.",
            [("1 replica, memory", [(64, "before", "64")]), ("3 replicas, memory", [(192, PINK, "192")]),
             ("3 replicas, Redis", [(64, AFTER, "64")])],
            220, [0, 50, 100, 150, 200], "requests admitted in 60 s",
            [("before", "control"), (PINK, "per-Pod buckets"), (AFTER, "shared Redis bucket")],
            limit=(64.90, "bound", "64.90"))

    write("2026-11-23-a10g-capacity/charts/pilot-ttft-p99.svg", capacity())

    # hack/prefix-route/2026-12-08-gpu-case/gpu-case/routing-verdict.txt, the arm table at its end.
    blocks = [("shared-941", 0.5589, 0.8201), ("shared-942", 0.5310, 0.8191)]
    columns("2026-12-08-prefix-routing-gpu/charts/hit-ratio.svg",
            "Engine prefix-cache hit ratio, LeastQueue and PrefixAffinity",
            "EKS, two A10G vLLM replicas, one run per cell. shared-941: 0.5589 against 0.8201; shared-942: 0.5310 against 0.8191.",
            [(blk, [(lq, "before", f"{lq:.4f}"), (pa, AFTER, f"{pa:.4f}")]) for blk, lq, pa in blocks],
            1.0, [0, 0.25, 0.5, 0.75, 1.0], "hit ratio",
            [("before", "LeastQueue"), (AFTER, "PrefixAffinity")], width=600, fmt=lambda v: f"{v:.2f}")

    # Same file: TTFT p99 with each prefix group's first request, a compulsory miss, left out.
    blocks = [("shared-941", 2012.6, 749.7), ("shared-942", 1996.2, 1114.3)]
    columns("2026-12-08-prefix-routing-gpu/charts/ttft-p99-warm.svg",
            "TTFT p99 without compulsory misses",
            "Same run. shared-941: 2,012.6 ms against 749.7 ms; shared-942: 1,996.2 ms against 1,114.3 ms.",
            [(blk, [(lq, "before", f"{lq:,.1f}"), (pa, AFTER, f"{pa:,.1f}")]) for blk, lq, pa in blocks],
            2400, [0, 500, 1000, 1500, 2000], "TTFT p99 (ms)",
            [("before", "LeastQueue"), (AFTER, "PrefixAffinity")], width=600)

    # hack/prefix-route/2026-12-09-routing-2x2/eks-session-20261209T165534Z/prefix-route-study/verdict.txt:19-26,
    # the cell table; each pair is PrefixAffinity, then PendingPrefill, at one block and budget.
    # Bars at one budget stand 42 px apart, so their labels are whole milliseconds; the description keeps one place.
    pairs = [("shared-942, 512", 2610.1, 2470.3, 0.8191, 0.7926), ("shared-942, 2048", 1972.2, 1865.7, 0.8191, 0.7822),
             ("shared-945, 512", 2349.2, 2368.1, 0.8215, 0.7872), ("shared-945, 2048", 1995.2, 1855.4, 0.8215, 0.7924)]
    columns("2026-12-09-routing-2x2/charts/ttft-p99.svg",
            "Full TTFT p99, PrefixAffinity and PendingPrefill, at two step budgets",
            "EKS, two A10G vLLM replicas, one run per cell. shared-942 at 512: 2,610.1 against 2,470.3 ms; at 2048: "
            "1,972.2 against 1,865.7 ms. shared-945 at 512: 2,349.2 against 2,368.1 ms; at 2048: 1,995.2 against 1,855.4 ms.",
            [(lbl, [(pa, "before", f"{pa:,.0f}"), (pp, AFTER, f"{pp:,.0f}")]) for lbl, pa, pp, _, _ in pairs],
            3000, [0, 500, 1000, 1500, 2000, 2500, 3000], "TTFT p99 (ms)",
            [("before", "PrefixAffinity"), (AFTER, "PendingPrefill")], width=760)

    # Same lines, the H column.
    # Bars at one budget stand 42 px apart, so their labels are rounded to fit; the description keeps four places.
    columns("2026-12-09-routing-2x2/charts/hit-ratio.svg",
            "Engine prefix-cache hit ratio, PrefixAffinity and PendingPrefill",
            "Same run. shared-942 at 512: 0.8191 against 0.7926; at 2048: 0.8191 against 0.7822. "
            "shared-945 at 512: 0.8215 against 0.7872; at 2048: 0.8215 against 0.7924.",
            [(lbl, [(pa, "before", f"{pa:.3f}"), (pp, AFTER, f"{pp:.3f}")]) for lbl, _, _, pa, pp in pairs],
            1.0, [0, 0.25, 0.5, 0.75, 1.0], "hit ratio",
            [("before", "PrefixAffinity"), (AFTER, "PendingPrefill")], width=760, fmt=lambda v: f"{v:.2f}")

    # hack/eks-serve/pool-study/runs/eks-session-20261223T1327Z/pool-study/verdict.txt:4-9, the cell table.
    cells = [("block 851", 59.2, 1149.3, 6332.9, 3286.5), ("block 852", 58.5, 1143.0, 4689.6, 2784.7),
             ("block 853", 60.0, 1125.5, 5104.1, 2999.6)]
    columns("2026-12-23-pooled-vs-dedicated/charts/premium-ttft-p99.svg",
            "Premium TTFT p99 per block, one card per tenant and both tenants on both cards",
            "EKS, two A10Gs, one run per cell. Dedicated2 59.2, 58.5 and 60.0 ms; Pooled2 1,149.3, 1,143.0 and 1,125.5 ms; SLO 600 ms.",
            [(blk, [(d, SERIES1, f"{d:,.1f}"), (p, SERIES2, f"{p:,.0f}")]) for blk, d, p, _, _ in cells],
            1300, [0, 200, 400, 600, 800, 1000, 1200], "premium TTFT p99 (ms)",
            [(SERIES1, "one card per tenant"), (SERIES2, "both tenants on both cards")], limit=(600, "SLO", "600 ms"))
    columns("2026-12-23-pooled-vs-dedicated/charts/contender-p95.svg",
            "Contender p95 to the last token per block, one card per tenant and both tenants on both cards",
            "Same run. Dedicated2 6,332.9, 4,689.6 and 5,104.1 ms; Pooled2 3,286.5, 2,784.7 and 2,999.6 ms.",
            [(blk, [(d / 1000, SERIES1, f"{d / 1000:.2f}"), (p / 1000, SERIES2, f"{p / 1000:.2f}")]) for blk, _, _, d, p in cells],
            7, [0, 1, 2, 3, 4, 5, 6, 7], "contender p95 to the last token (s)",
            [(SERIES1, "one card per tenant"), (SERIES2, "both tenants on both cards")])


def ratio_strip(blocks):
    # Axis 0 to 1; the limit is the registered 0.85.
    x0, x1, cy = 150, 620, 70
    x = lambda v: x0 + (x1 - x0) * v
    b = []
    for tv in [0, 0.25, 0.5, 0.75, 1.0]:
        b.append(vline(x(tv), 40, 96) + t(x(tv), 114, f"{tv:g}", 12, "middle", MUTE))
    b.append(t((x0 + x1) / 2, 136, "premium TTFT p99, HoldCap / Off", 13, "middle", MUTE))
    b.append(vline(x(0.85), 40, 96, BEFORE_LINE, 1.2, "3 4") + t(x(0.85), 32, "limit 0.85", 13, "middle", INK, True))
    vals = [float(r) for *_, r in blocks]
    b.append(hline(x(min(vals)), x(max(vals)), cy, AFTER, 2.6))
    for v in vals:
        b.append(f'<circle cx="{x(v):.1f}" cy="{cy}" r="5" fill="{AFTER}"/>')
    b.append(t(x(min(vals)) - 10, cy + 5, "0.280", 13, "end", INK, True))
    b.append(t(x(max(vals)) + 10, cy + 5, "0.305", 13, "start", INK, True))
    b.append(t(16, cy + 5, "three blocks", 14))
    return svg(720, 150, "Premium TTFT p99 ratio, HoldCap over Off, three blocks",
               "Ratios 0.280, 0.283 and 0.305 against a registered limit of 0.85.", b)


def capacity():
    # experiments/a10g-capacity/RESULTS.md:27-38; stability limit 2,000 ms at :23.
    rungs = ["3", "4", "5", "6", "8", "10"]
    s2 = [230.5, 279.0, 232.5, 292.2, 1688.9, 15142.3]
    s3 = [228.0, 276.5, 230.4, 297.5, 1643.6, 15239.9]
    x0, x1, top, bottom = 110, 600, 62, 262
    lo, hi = 2, math.log10(30000)
    y = lambda v: bottom - (bottom - top) * (math.log10(v) - lo) / (hi - lo)
    b = []
    for tv, lab in [(100, "100"), (300, "300"), (1000, "1,000"), (3000, "3,000"), (10000, "10,000"), (30000, "30,000")]:
        b.append(hline(x0, x1, y(tv)) + t(x0 - 8, y(tv) + 5, lab, 13, "end", MUTE))
    b.append(yaxis_title(30, (top + bottom) / 2, "TTFT p99 (ms, log scale)"))
    b.append(hline(x0, x1, y(2000), BEFORE_LINE, 1.2, "3 4"))
    b.append(t(x1 + 8, y(2000) + 4, "limit", 13, "start", INK, True) + t(x1 + 8, y(2000) + 22, "2,000ms", 13, "start", INK, True))
    gw = (x1 - x0) / len(rungs)
    for i, r in enumerate(rungs):
        cx = x0 + gw * (i + 0.5)
        for j, (v, c) in enumerate([(s2[i], CAT1), (s3[i], CAT2)]):
            bx = cx - 40 + j * 42
            b.append(bar(bx, y(v), bottom - y(v), c))
        b.append(t(cx, bottom + 22, r, 14, "middle", INK, True))
        b.append(t(cx, bottom + 48, f"{s2[i]:,.1f}", 13, "middle", INK))
        b.append(t(cx, bottom + 70, f"{s3[i]:,.1f}", 13, "middle", INK))
    b.append(t(x0 - 8, bottom + 22, "req/s", 12, "end", MUTE))
    b.append(t(x0 - 8, bottom + 48, "session 2", 12, "end", CAT1))
    b.append(t(x0 - 8, bottom + 70, "session 3", 12, "end", CAT2))
    b.append(hline(x0, x1, bottom, LINE))
    b.append(key(x0, 24, CAT1, "session 2") + key(x0 + 130, 24, CAT2, "session 3"))
    return svg(720, bottom + 86, "TTFT p99 per pilot rung, two sessions",
               "One A10G, 60 s per rung. 3 to 6 req/s stay at 228.0 to 297.5 ms; 8 req/s 1,688.9 and 1,643.6 ms; "
               "10 req/s 15,142.3 and 15,239.9 ms; limit 2,000 ms.", b)


if __name__ == "__main__":
    main()
