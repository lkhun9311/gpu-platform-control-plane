"""Makes the PNGs and the walkthrough video from the SVGs, and only those whose SVG changed.

It needs Chrome and ffmpeg, so it runs by hand; what each picture was made from is written to rendered.sha256, which the check reads instead.
"""
import os
import re
import shutil
import subprocess
import tempfile

import walk
from engine import slurp

RENDERED = 'rendered.sha256'


def chrome():
    for name in (os.environ.get('CHROME'), 'google-chrome', 'chromium', 'chromium-browser'):
        if name and shutil.which(name):
            return name
    raise SystemExit('rendering needs Chrome; set CHROME to its path')


def png(svg_text, out, w, h, scale):
    with tempfile.TemporaryDirectory() as t:
        with open(os.path.join(t, 'p.html'), 'w', encoding='utf-8') as f:
            f.write(f'<!DOCTYPE html><meta charset="utf-8"><style>html,body{{margin:0;background:#fff}}svg{{display:block;width:{w}px;height:{h}px}}</style>{svg_text}')
        p = subprocess.run([chrome(), '--headless=new', '--no-sandbox', '--disable-gpu', '--hide-scrollbars', f'--user-data-dir={t}/profile', f'--force-device-scale-factor={scale}',
                            f'--window-size={w},{h}', f'--screenshot={out}', f'file://{t}/p.html'], capture_output=True, text=True, timeout=180)
        if p.returncode or not os.path.exists(out):
            raise SystemExit(f'Chrome did not write {out}:\n{p.stderr[-600:]}')


def video(out):
    with tempfile.TemporaryDirectory() as t:
        frames, args, chain, at, prev, made = walk.keyframes(), [], [], 0.0, '[0:v]', {}
        for i, (svg, fade, hold) in enumerate(frames):
            if svg not in made:
                made[svg] = f'{t}/{i}.png'
                png(svg, made[svg], walk.VIDEO_W, walk.VIDEO_H, 1)
            after = frames[i + 1][1] if i + 1 < len(frames) else 0
            args += ['-loop', '1', '-framerate', str(walk.FPS), '-t', f'{fade + hold + after:.2f}', '-i', made[svg]]
            if i:
                chain.append(f'{prev}[{i}:v]xfade=transition=fade:duration={fade}:offset={at:.2f}[v{i}]')
                prev = f'[v{i}]'
            at += fade + hold
        subprocess.run(['ffmpeg', '-y', '-loglevel', 'error', *args, '-filter_complex', ';'.join(chain), '-map', prev, '-an', '-c:v', 'libx264', '-preset', 'slow', '-crf', '20',
                        '-pix_fmt', 'yuv420p', '-movflags', '+faststart', '-map_metadata', '-1', out], check=True)


def run(docs, files, want):
    path = os.path.join(docs, RENDERED)
    have = {}
    if os.path.exists(path):
        have = dict(reversed(ln.split()) for ln in slurp(path).splitlines() if ln.strip())
    for p, h in want.items():
        out = os.path.join(docs, p)
        if have.get(p) == h and os.path.exists(out):
            continue
        if os.path.exists(out):
            os.remove(out)
        if p.endswith('.mp4'):
            video(out)
        elif p.startswith('walkthrough/'):
            png(walk.frame(0), out, walk.VIDEO_W, walk.VIDEO_H, 1)
        else:
            svg = files[p[:-4] + '.svg'][0]
            w, height = map(int, re.search(r'viewBox="0 0 (\d+) (\d+)"', svg).groups())
            png(svg, out, w, height, 2)
        have[p] = h
        # Written after each picture, so a render that stops halfway keeps what it finished.
        with open(path, 'w', encoding='utf-8') as f:
            f.write(''.join(f'{have[q]}  {q}\n' for q in sorted(have) if q in want))
        print('rendered docs/architecture/' + p)
