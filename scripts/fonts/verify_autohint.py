"""Exercise the shipped fonts with native and Linux-style forced auto-hinting.

This invokes FreeType directly; it does not pretend to run a Linux browser.
The forced mode catches cross-script glyph aliases that DirectWrite and our
embedded TrueType instructions can hide on Windows.
"""
from io import BytesIO

import freetype as ft
from fontTools.ttLib import TTFont

from build_fonts import WEB


def ink_bounds(face, char, flags, threshold):
    face.load_char(char, flags | ft.FT_LOAD_RENDER)
    glyph = face.glyph
    bitmap = glyph.bitmap
    pixels = bitmap.buffer
    rows = [y for y in range(bitmap.rows)
            if any(value > threshold for value in
                   pixels[y * bitmap.pitch:y * bitmap.pitch + bitmap.width])]
    assert rows, ('invisible glyph', char)
    return glyph.bitmap_top - min(rows), glyph.bitmap_top - max(rows) - 1


def check(path):
    font = TTFont(path, recalcTimestamp=False, recalcBBoxes=False)
    font.flavor = None
    data = BytesIO()
    font.save(data)
    face = ft.Face.from_bytes(data.getvalue())
    weight = font['OS/2'].usWeightClass
    threshold = 16 if weight == 300 else 64
    modes = {'native': ft.FT_LOAD_DEFAULT,
             'auto': ft.FT_LOAD_FORCE_AUTOHINT,
             'auto-light': ft.FT_LOAD_FORCE_AUTOHINT | ft.FT_LOAD_TARGET_LIGHT}
    samples = {'latin': 'BUILDINSTRUCTIONSLOADEDCREATHEM',
               'cyrillic': '\u0413\u0415\u0416\u0418\u041f\u041d\u0428'}
    count = 0
    for mode, flags in modes.items():
        for scale in [1, 1.25, 2]:
            for size in [11, 12, 13, 14, 16]:
                face.set_char_size(0, round(size * scale * 64), 72, 72)
                for script, text in samples.items():
                    bounds = [ink_bounds(face, char, flags, threshold)
                              for char in sorted(set(text))]
                    tops, bottoms = zip(*bounds)
                    # The screenshot's English instruction/mode pills must
                    # have exactly one cap line, including forced auto-hint.
                    exact = path.name == 'rajdhani-600.woff2' and script == 'latin' and size == 11 and scale == 1
                    allowed = 0 if exact else 1
                    assert max(tops) - min(tops) <= allowed, (path.name, mode, script, size, scale, 'tops', bounds)
                    assert max(bottoms) - min(bottoms) <= 1, (path.name, mode, script, size, scale, 'bottoms', bounds)
                    count += 1
    print(path.name, 'PASS', count, 'FreeType cap/baseline checks')


if __name__ == '__main__':
    print('FreeType', '.'.join(map(str, ft.version())))
    for family, weights in [('orbitron', [400, 700, 900]), ('rajdhani', [300, 400, 500, 600, 700])]:
        for weight in weights:
            check(WEB / 'assets/fonts' / f'{family}-{weight}.woff2')
