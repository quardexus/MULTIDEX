"""Fetch the pinned OFL drawing references used by build_fonts.py."""
from concurrent.futures import ThreadPoolExecutor
import hashlib
import json
import os
from pathlib import Path
import shutil
import urllib.parse
import urllib.request

ROOT = Path(__file__).resolve().parents[2]
CACHE = ROOT / '.release-deps' / 'font-sources'
SHA = '9710da1eacb3be272583c3224dcb70f9da6eadbb'
BASE = 'https://raw.githubusercontent.com/google/fonts/' + SHA + '/ofl/'
SOURCES = {
    'exo2.ttf': 'exo2/Exo2[wght].ttf',
    'arabic.ttf': 'changa/Changa[wght].ttf',
    'bengali.ttf': 'anekbangla/AnekBangla[wdth,wght].ttf',
    'han.ttf': 'notosanssc/NotoSansSC[wght].ttf',
    'japanese.ttf': 'notosansjp/NotoSansJP[wght].ttf',
    'korean.ttf': 'notosanskr/NotoSansKR[wght].ttf',
}
for weight, style in [(300, 'Light'), (400, 'Regular'), (500, 'Medium'), (600, 'SemiBold'), (700, 'Bold')]:
    SOURCES[f'thai-{weight}.ttf'] = f'chakrapetch/ChakraPetch-{style}.ttf'
for family in ['exo2', 'inter', 'orbitron', 'rajdhani', 'changa', 'anekbangla', 'chakrapetch', 'notosanssc', 'notosansjp', 'notosanskr']:
    SOURCES[f'{family}-OFL.txt'] = f'{family}/OFL.txt'


def fetch(item, expected_sha=None):
    name, relative = item
    url = BASE + urllib.parse.quote(relative)
    target = CACHE / name
    if not target.exists():
        with urllib.request.urlopen(url, timeout=90) as response:
            data = response.read()
        digest = hashlib.sha256(data).hexdigest()
        if expected_sha and digest != expected_sha:
            raise SystemExit(f'Checksum mismatch for {name}: got {digest}, expected {expected_sha}')
        tmp = target.with_name(f'.{name}.tmp')
        tmp.write_bytes(data)
        tmp.replace(target)
    digest = hashlib.sha256(target.read_bytes()).hexdigest()
    if expected_sha and digest != expected_sha:
        raise SystemExit(f'Checksum mismatch for {name}: got {digest}, expected {expected_sha}')
    print(name, target.stat().st_size, flush=True)
    return name, {'url': url, 'sha256': digest}


if __name__ == '__main__':
    CACHE.mkdir(parents=True, exist_ok=True)
    manifest_file = Path(__file__).with_name('sources.json')
    expected = json.loads(manifest_file.read_text('utf-8')) if manifest_file.exists() else None
    with ThreadPoolExecutor(max_workers=4) as pool:
        manifest = dict(pool.map(lambda item: fetch(item, (expected or {}).get(item[0], {}).get('sha256')), SOURCES.items()))
    # Original Orbitron/Rajdhani drawing masters are verified by exact SHA-256
    # from sources.json. Place them in .release-deps/font-sources or point
    # MULTIDEX_FONT_MASTERS_DIR to a directory holding the verified TTF masters.
    masters_dir = Path(os.environ['MULTIDEX_FONT_MASTERS_DIR']) if os.environ.get('MULTIDEX_FONT_MASTERS_DIR') else None
    for family, weights in [('orbitron', [400, 700, 900]), ('rajdhani', [300, 400, 500, 600, 700])]:
        for weight in weights:
            name = f'{family}-{weight}.ttf'
            target = CACHE / name
            if not target.exists():
                if masters_dir is not None and (masters_dir / name).exists():
                    shutil.copy2(masters_dir / name, target)
                else:
                    raise SystemExit(
                        f'Missing upstream drawing master {target}; place verified Orbitron/Rajdhani TTF masters in '
                        f'{CACHE} or set MULTIDEX_FONT_MASTERS_DIR.'
                    )
            manifest[name] = {'source': 'upstream-master', 'sha256': hashlib.sha256(target.read_bytes()).hexdigest()}
    # Inter WOFF2 files are shipped unmodified; verify their exact checked-in checksums.
    app_dir = Path(__file__).resolve().parents[2]
    for weight in [300, 400, 500, 600]:
        name = f'inter-{weight}.woff2'
        rel = f'internal/web/webapp/assets/fonts/{name}'
        asset_path = app_dir / rel
        manifest[name] = {'asset': rel, 'sha256': hashlib.sha256(asset_path.read_bytes()).hexdigest()}
    if expected is not None and manifest != expected:
        raise SystemExit('Source checksums differ from sources.json; do not build from unverified references')
    manifest_file.write_text(json.dumps(manifest, indent=2) + '\n', encoding='utf-8')
