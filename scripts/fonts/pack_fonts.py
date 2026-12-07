"""Package verified masters as WOFF2 without changing their outlines or metrics."""
from pathlib import Path
import shutil
from fontTools.ttLib import TTFont
from build_fonts import OUT, WEB, CACHE

fonts=WEB/'assets/fonts'
names=[f'{family}-{weight}' for family,weights in [
    ('orbitron',[400,700,900]),('rajdhani',[300,400,500,600,700]),
    ('inter',[300,400,500,600])] for weight in weights]
for name in names:
    source=fonts/(name+'.ttf') if name.startswith('inter') else OUT/(name+'.ttf')
    if not source.exists() and name.startswith('inter'):
        # Inter is not part of the technical-face extension. Reuse its exact
        # shipped bytes on subsequent builds instead of recompressing WOFF2.
        target=fonts/(name+'.woff2')
        if not target.is_file():raise FileNotFoundError(target)
        print(target.name,target.stat().st_size,'bytes (unchanged)',flush=True)
        continue
    # Preserving stored bounds is essential: recalculation shifts some original
    # glyph origins despite identical outlines (notably the UI asterisk).
    font=TTFont(source,recalcTimestamp=False,recalcBBoxes=False)
    font.flavor='woff2'
    target=fonts/(name+'.woff2')
    font.save(target)
    check=TTFont(target,recalcTimestamp=False,recalcBBoxes=False)
    assert font.getBestCmap()==check.getBestCmap(),name
    assert font['hmtx'].metrics==check['hmtx'].metrics,name
    print(target.name,target.stat().st_size,flush=True)
    old=fonts/(name+'.ttf')
    if old.exists():old.unlink()
shutil.copy2(CACHE/'exo2-OFL.txt',fonts/'licenses/exo2-OFL.txt')
