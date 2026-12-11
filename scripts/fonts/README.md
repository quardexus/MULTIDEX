# Multidex technical fonts

The existing CSS family aliases stay unchanged. `orbitron-*.woff2` contain
**Multidex Display**; `rajdhani-*.woff2` contain **Multidex UI**. These new internal
names comply with the upstream reserved font names. Inter and monospace text
are unchanged. This is an outline/font-table change, not CSS stretching,
letter-spacing, a browser filter, or a stack of system-font substitutes.

The original Latin drawings, advances, kerning, Devanagari UI drawings and
vertical layout metrics remain intact. Cyrillic uses Exo 2 anatomy fitted to
the masters' stem weights, cap/x-heights and widths. Shared shapes copy
the original Latin drawings; distinct Cyrillic letters retain balanced counters
and consistent strokes. Display glyphs have clipped corners; small UI glyphs
retain smoother curves. Extended Latin/Vietnamese accents reuse original
master marks where available. Russian and Ukrainian include both cases,
Ё/Й and Є/І/Ї/Ґ.

Shared Latin/Cyrillic shapes have separate glyph IDs with identical drawings
and advances. FreeType can force its own auto-hinter on Linux and ignore the
embedded instructions; sharing IDs then assigns some English capitals to
Cyrillic alignment zones and mixes 7 px and 8 px letters at 11 px. Separate
IDs prevent that script-assignment conflict without changing the font design.

All technical weights are hinted after merging. Latin and Cyrillic explicitly
share one set of pixel alignment zones, including glyphs used by both scripts.
Without this rule, the 11 px instruction pill mixed 7 px and 8 px capitals.
Hinting intentionally changes small-size rasterization, not the original Latin
outlines or advances. Each new Cyrillic glyph has its own fitted sidebearings;
wide glyphs no longer inherit H's translation and overlap the next letter.

Arabic, Bengali, Thai and CJK use OFL anatomical/shaping references without
a global corner filter that would distort small counters or joins. The build
preserves joining, conjunct, mark-positioning and localized-form tables.
Chinese, Japanese and Korean Han forms use OpenType `locl`, selected by the
document's existing language. These scripts must not be converted to isolated
Latin-like character cells. Sources and exact checksums are in `sources.json`.

The web repertoire covers every letter/mark and used fullwidth CJK punctuation
in all 20 shipped dictionaries and
language names, including upper/lowercase UI transformations, plus complete
source alphabets for Arabic, Bengali, Devanagari, Thai, Japanese kana and Korean
jamo. Technical time units include the micro sign, Greek lowercase mu and its
uppercase UI form; the Exo 2 donor uses the same fitted stroke/height treatment
as Cyrillic, while capital mu preserves the original M drawing.
Han ideographs and precomposed Hangul syllables are a UI subset, not a
claim to contain every Unicode ideograph/syllable. Text outside that subset
uses the existing browser fallback. Rebuild when dictionaries add characters so the bundled WOFF2 repertoire stays
aligned with the shipped UI locales.

## Rebuild

Python 3.10+, fonttools 4.66.1, brotli 1.2.0, uharfbuzz 0.56.2,
[ttfautohint-py](https://github.com/fonttools/ttfautohint-py) 0.6.1 and
freetype-py 2.5.1 are development
tools only. A normal application build embeds the checked-in WOFF2s and needs no
Python, network font service or installed system font.

```powershell
python -m pip install -r scripts/fonts/requirements.txt
python scripts/fonts/fetch_sources.py
python scripts/fonts/build_fonts.py
python scripts/fonts/verify_fonts.py
python scripts/fonts/pack_fonts.py
python scripts/fonts/verify_autohint.py
node scripts/fonts/preview.js
```

Sources are cached in `.release-deps/font-sources`; original Orbitron and
Rajdhani TTF drawing masters are verified against the exact SHA-256 checksums
recorded in `sources.json` (provide them in `.release-deps/font-sources` or set
`MULTIDEX_FONT_MASTERS_DIR` when rebuilding from scratch).
Normal builds embed the checked-in WOFF2 files directly and do not invoke the
font generator. The downloader checks SHA-256 against `sources.json`.
Generated files and specimens are in `.release-deps/font-build`. After checking
the specimen and `verify_fonts.py`, `pack_fonts.py` packs the eight technical
fonts and four Inter weights into WOFF2 and verifies cmap/advance round trips.
WOFF2 is lossless. Browser tests check unchanged English widths/baselines and
consistent Cyrillic capital heights at 11–16 px, at 100% and 125% scale. The
11 px/600 instruction-pills regression requires exact cap alignment. Keep the
OFL notices with the shipped fonts. The FreeType check also renders native,
forced auto-hint and light auto-hint modes at 100%, 125% and 200% scale.
This is a rasterizer regression check, not a substitute for native OS browser QA.

The verifier checks all locale letters, all original encoded outlines/advances,
Latin shaping, decomposed diacritics, complex-script shaping and Japanese Han
variants. The preview uses the browser renderer at ordinary UI sizes. Original
font references: [Orbitron](https://github.com/theleagueof/orbitron),
[Rajdhani](https://github.com/itfoundry/rajdhani),
[Google Fonts OFL sources](https://github.com/google/fonts/tree/9710da1eacb3be272583c3224dcb70f9da6eadbb/ofl).

The checked-in WOFF2 files and SIL OFL 1.1 notices under
`internal/web/webapp/assets/fonts/` are self-contained and require no font
downloads or historical Git objects for building or running Multidex.
