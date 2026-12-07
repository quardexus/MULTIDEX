"""Check coverage, shaping and unchanged original Latin drawing masters."""
import argparse
from pathlib import Path
import unicodedata as ud
import uharfbuzz as hb
from fontTools.ttLib import TTFont
from fontTools.pens.recordingPen import DecomposingRecordingPen
from build_fonts import CACHE, OUT, WEB, CYRILLIC_IDENTICAL, corpus, bounds


def shape(path,text,language='en'):
    face=hb.Face(Path(path).read_bytes());font=hb.Font(face)
    buf=hb.Buffer();buf.add_str(text);buf.guess_segment_properties();buf.language=language
    hb.shape(font,buf)
    return list(zip(buf.glyph_infos,buf.glyph_positions))


def outlines(font,name):
    pen=DecomposingRecordingPen(font.getGlyphSet());font.getGlyphSet()[name].draw(pen);return pen.value


def check(path):
    f=TTFont(path);old=TTFont(CACHE/path.name)
    cm=f.getBestCmap();letters={c for c in corpus() if ud.category(chr(c))[0] in 'LM'
        or (0xFF00<=c<0xFF60 and ud.category(chr(c)).startswith('P'))}
    latin_ids={cm[c] for c in cm if c<0x250}
    cyrillic_ids={cm[c] for c in cm if 0x400<=c<0x530}
    assert not latin_ids & cyrillic_ids,(path.name,'cross-script glyph aliases break forced auto-hinting')
    for cy,latin in CYRILLIC_IDENTICAL.items():
        assert f['hmtx'][cm[ord(cy)]]==f['hmtx'][cm[ord(latin)]],(path.name,'cloned advance',cy)
        assert outlines(f,cm[ord(cy)])==outlines(f,cm[ord(latin)]),(path.name,'cloned origin/outline',cy)
        stored=lambda name:tuple(getattr(f['glyf'][name],attr,None) for attr in ['xMin','yMin','xMax','yMax'])
        assert stored(cm[ord(cy)])==stored(cm[ord(latin)]),(path.name,'cloned stored bounds',cy)
    missing=letters-set(cm)
    assert not missing,(path.name,'missing locale glyphs',sorted(missing))
    for code,name in old.getBestCmap().items():
        assert f['hmtx'][cm[code]]==old['hmtx'][name],(path.name,'advance',hex(code))
        assert outlines(f,cm[code])==outlines(old,name),(path.name,'original outline',hex(code))
    for char in 'БГЖЗИЛПУФЦЧШЩЪЫЬЭЮЯбгджзийклмнптфцчшщъыьэюя':
        name=cm[ord(char)];b=bounds(f,name);advance=f['hmtx'][name][0]
        assert b[0]>=0 and b[2]<=advance,(path.name,'Cyrillic overhang',char,b,advance)
        assert len(f['glyf'][name].program.getBytecode())>0,(path.name,'unhinted Cyrillic',char)
    for text in ['MULTIDEX Digital Control Nexus','AVATAR WA To fi ff fl 0123456789','The quick brown fox jumps over a lazy dog.']:
        actual=shape(path,text);before=shape(CACHE/path.name,text)
        positions=lambda shaped:[(p.x_advance,p.y_advance,p.x_offset,p.y_offset) for _,p in shaped]
        assert positions(actual)==positions(before),(path.name,'Latin layout changed',text)
    samples={'en':'µs μs ΜS','ru':'Съешь ещё этих мягких французских булок','uk':'Ґрунт Україна Європа їжак','vi':'Tiếng Việt điều khiển',
             'ar':'العربية الشخصية الإعدادات','bn':'বাংলা প্রোফাইল সেটিংস','hi':'हिन्दी प्रोफ़ाइल सेटिंग्स',
             'th':'การตั้งค่าโปรไฟล์','ja':'設定プロフィール直骨','zh':'设置个人资料直骨','ko':'설정프로필'}
    for lang,text in samples.items():
        for form in [text,ud.normalize('NFD',text)]:
            shaped=shape(path,form,lang)
            assert all(i.codepoint!=0 for i,_ in shaped),(path.name,'notdef',lang,form)
            assert all(abs(p.x_advance)<2000 and abs(p.y_offset)<1500 for _,p in shaped),(path.name,'bad shaping',lang)
    for text in ['直','骨']:
        zh=shape(path,text,'zh');ja=shape(path,text,'ja');ko=shape(path,text,'ko')
        # Retain source-localized Han forms rather than showing SC forms in JA.
        assert [i.codepoint for i,_ in ja]!=[i.codepoint for i,_ in zh],(path.name,'missing JAN locl',text)
    print(path.name,'PASS',len(cm),'encoded characters; locale coverage, original outlines, Latin metrics and shaping')


if __name__=='__main__':
    parser=argparse.ArgumentParser();parser.add_argument('--directory',type=Path,default=OUT);parser.add_argument('--file')
    args=parser.parse_args()
    paths=[args.directory/args.file] if args.file else [args.directory/f'{family}-{weight}.ttf' for family,weights in [('orbitron',[400,700,900]),('rajdhani',[300,400,500,600,700])] for weight in weights]
    for path in paths:check(path)
