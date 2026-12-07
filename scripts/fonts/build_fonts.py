"""Build Multidex's multilingual display/UI masters without changing CSS.

TrueType masters are packaged losslessly as WOFF2 for delivery. Internal family names are new
because the original OFL families have reserved names. Latin outlines, advances,
kerning and vertical layout metrics are retained. See README.md for repertoire.
"""
from __future__ import annotations

import argparse
import copy
import hashlib
from io import BytesIO
import inspect
import json
import logging
import math
from pathlib import Path
import subprocess
import sys
import unicodedata as ud

from fontTools import subset
from fontTools import __version__ as fonttools_version
from fontTools.merge import Merger
from fontTools.pens.basePen import BasePen
from fontTools.pens.pointInsidePen import PointInsidePen
from fontTools.pens.recordingPen import DecomposingRecordingPen
from fontTools.pens.boundsPen import BoundsPen
from fontTools.pens.transformPen import TransformPen
from fontTools.pens.ttGlyphPen import TTGlyphPen
from fontTools.ttLib import TTFont
from fontTools.ttLib.tables import otTables
from fontTools.ttLib.scaleUpem import scale_upem
from fontTools.varLib.instancer import instantiateVariableFont

ROOT = Path(__file__).resolve().parents[2]
WEB = ROOT / 'internal/web/webapp'
CACHE = ROOT / '.release-deps/font-sources'
OUT = ROOT / '.release-deps/font-build'
FIXED_TIME = 3863462400
CYRILLIC_IDENTICAL = {'А':'A','В':'B','Е':'E','К':'K','М':'M','Н':'H','О':'O','Р':'P','С':'C','Т':'T','Х':'X','І':'I',
                     'а':'a','е':'e','о':'o','р':'p','с':'c','у':'y','х':'x','і':'i'}
TECHNICAL_DONOR_CODES = {0x00B5, 0x03BC}  # Micro sign and Greek lowercase mu.
logging.getLogger('fontTools.subset').setLevel(logging.ERROR)


def polygon(pen, points, reverse=False):
    pts = points if reverse else list(reversed(points))
    pen.moveTo(pts[0])
    for p in pts[1:]:
        pen.lineTo(p)
    pen.closePath()


def rect(pen, x0, y0, x1, y1, cut=0, reverse=False):
    cut = min(cut, abs(x1-x0)/2, abs(y1-y0)/2)
    polygon(pen, [(x0+cut,y0),(x1-cut,y0),(x1,y0+cut),(x1,y1-cut),
                  (x1-cut,y1),(x0+cut,y1),(x0,y1-cut),(x0,y0+cut)], reverse)


def stem(pen, x0, y0, x1, y1, thickness):
    dx, dy = x1-x0, y1-y0
    length = math.hypot(dx,dy)
    nx, ny = -dy/length*thickness/2, dx/length*thickness/2
    polygon(pen, [(x0-nx,y0-ny),(x1-nx,y1-ny),(x1+nx,y1+ny),(x0+nx,y0+ny)])


def ring(pen, x0, y0, x1, y1, thickness, cut):
    thickness=min(thickness,(x1-x0)*.33,(y1-y0)*.33)
    rect(pen,x0,y0,x1,y1,cut)
    rect(pen,x0+thickness,y0+thickness,x1-thickness,y1-thickness,
         max(0,cut-thickness*.55),True)


def add(font, code, glyph, width):
    name = f'mdx{code:04X}'
    font['glyf'][name] = glyph
    if name not in font.getGlyphOrder():
        font.setGlyphOrder(font.getGlyphOrder()+[name])
    glyph.recalcBounds(font['glyf'])
    font['hmtx'][name] = (round(width), getattr(glyph,'xMin',0))
    for table in font['cmap'].tables:
        if table.isUnicode() and table.format in [4,12]:
            table.cmap[code] = name
    return name


def copy_glyph(font, code, name):
    # FreeType's forced auto-hinter assigns a script to each glyph ID, not
    # each character. A shared Latin/Cyrillic ID sends only some English
    # capitals through Cyrillic blue zones, mixing 7 and 8 px caps at 11 px.
    # Keep the identical drawing and metrics, but give each script its own ID.
    target = add(font, code, copy.deepcopy(font['glyf'][name]), font['hmtx'][name][0])
    font['hmtx'][target] = font['hmtx'][name]
    # add() computes control-point bounds; the masters sometimes store tighter
    # curve bounds. Keep their phantom-point origin for this copy as well.
    for attr in ['xMin', 'yMin', 'xMax', 'yMax']:
        if hasattr(font['glyf'][name], attr):
            setattr(font['glyf'][target], attr, getattr(font['glyf'][name], attr))
    classes = getattr(font['GDEF'].table, 'GlyphClassDef', None) if 'GDEF' in font else None
    if classes and name in classes.classDefs:
        classes.classDefs[target] = classes.classDefs[name]


def bounds(font, name):
    pen = BoundsPen(font.getGlyphSet())
    font.getGlyphSet()[name].draw(pen)
    return pen.bounds


def component(font, pen, name, transform=(1,0,0,1,0,0)):
    font.getGlyphSet()[name].draw(TransformPen(pen, transform))


def thickness(f):
    name=f.getBestCmap()[72]; l,b,r,t=bounds(f,name)
    low,high=l,(l+r)/2;gs=f.getGlyphSet()
    for _ in range(18):
        x=(low+high)/2;p=PointInsidePen(gs,(x,t*.25));gs[name].draw(p)
        if p.getResult():low=x
        else:high=x
    return (low+high)/2-l

def horizontal(f):
    name=f.getBestCmap()[72];gs=f.getGlyphSet();l,b,r,t=bounds(f,name)
    crossings=[];previous=False
    for y in range(round(t)+1):
        p=PointInsidePen(gs,((l+r)/2,y));gs[name].draw(p);inside=p.getResult()
        if inside!=previous:crossings.append(y);previous=inside
    return crossings[1]-crossings[0]

def cyrillic(f, family):
    # Start with professional Cyrillic anatomy, then optically match H stems,
    # cap/x heights and sidebearings of each unchanged English master.
    # Horizontal and vertical strokes need separate weight interpolation:
    # scaling the whole donor uniformly makes wide display letters too thin.
    donor=TTFont(CACHE/'exo2.ttf',recalcTimestamp=False)
    opts=subset.Options();opts.hinting=False;opts.layout_features=['*']
    ss=subset.Subsetter(options=opts);ss.populate(unicodes=set(range(0x400,0x500))|TECHNICAL_DONOR_CODES|set(map(ord,'Hxn')));ss.subset(donor)
    master_h=bounds(f,f.getBestCmap()[72]);desired=thickness(f)
    lo,hi=100,900
    for _ in range(10):
        w=(lo+hi)/2;d=instantiateVariableFont(copy.deepcopy(donor),{'wght':w},inplace=True)
        bh=bounds(d,d.getBestCmap()[72]);sx=(master_h[2]-master_h[0])/(bh[2]-bh[0])
        if thickness(d)*sx<desired:lo=w
        else:hi=w
    source_weight=(lo+hi)/2
    d=instantiateVariableFont(donor,{'wght':source_weight},inplace=True)
    bh=bounds(d,d.getBestCmap()[72]);sx=(master_h[2]-master_h[0])/(bh[2]-bh[0])
    sy=f['OS/2'].sCapHeight/d['OS/2'].sCapHeight
    master_advance=f['hmtx'][f.getBestCmap()[72]][0]
    donor_advance=d['hmtx'][d.getBestCmap()[72]][0]
    spacing=(master_h[0]+master_advance-master_h[2])/(bh[0]+donor_advance-bh[2])
    donor_y=TTFont(CACHE/'exo2.ttf',recalcTimestamp=False)
    ss=subset.Subsetter(options=opts);ss.populate(unicodes=set(range(0x400,0x500))|TECHNICAL_DONOR_CODES|set(map(ord,'Hxn')));ss.subset(donor_y)
    lo,hi=100,900;wanted_horizontal=horizontal(f)
    for _ in range(10):
        w=(lo+hi)/2;dy=instantiateVariableFont(copy.deepcopy(donor_y),{'wght':w},inplace=True)
        if horizontal(dy)*sy<wanted_horizontal:lo=w
        else:hi=w
    dy=instantiateVariableFont(donor_y,{'wght':(lo+hi)/2},inplace=True)
    for name in d.getGlyphOrder():
        flattened=[]
        for instance in [d,dy]:
            recording=DecomposingRecordingPen(instance.getGlyphSet())
            instance.getGlyphSet()[name].draw(recording)
            pen=TTGlyphPen(None);recording.replay(pen)
            flattened.append(pen.glyph())
        g,gy=flattened
        coords,ends,flags=g.getCoordinates(d['glyf'])
        ycoords,yends,yflags=gy.getCoordinates(dy['glyf'])
        assert ends==yends and len(coords)==len(ycoords),name
        for i,xy in enumerate(coords):coords[i]=(xy[0],ycoords[i][1])
        if len(coords):g.coordinates=coords
        d['glyf'][name]=g
    cm=d.getBestCmap()
    for code,name in cm.items():
        if not 0x400<=code<0x500 and code not in TECHNICAL_DONOR_CODES:continue
        if code in TECHNICAL_DONOR_CODES and code in f.getBestCmap():continue
        if ud.normalize('NFD',chr(code))!=chr(code):continue
        p=TTGlyphPen(None)
        if family=='orbitron':
            q=TTGlyphPen(None);d.getGlyphSet()[name].draw(FacetPen(d.getGlyphSet(),q));g=q.glyph();gs=copy.deepcopy(d);gs['glyf'][name]=g
        else:gs=d
        recording=DecomposingRecordingPen(gs.getGlyphSet());gs.getGlyphSet()[name].draw(recording)
        recording.replay(p)
        g=p.glyph();co,_,_=g.getCoordinates(gs['glyf'])
        # Fit each glyph's actual sidebearings, not H's global translation.
        # Applying H's offset twice to every advance produced overhangs and
        # collisions in wide display letters such as Ge and Zhe.
        left,_,right,_=bounds(gs,name)
        lsb=round(max(0,left*spacing))
        rsb=round(max(0,(d['hmtx'][name][0]-right)*spacing))
        dx=lsb-left*sx
        xh=dy['OS/2'].sxHeight;th=f['OS/2'].sxHeight
        def ypos(y):
            if not chr(code).islower():return y*sy
            if y<=xh:return y*th/xh
            return th+(y-xh)*(f['OS/2'].sCapHeight-th)/(dy['OS/2'].sCapHeight-xh)
        for i,(x,y) in enumerate(co):co[i]=(round(x*sx+dx),round(ypos(y)))
        g.coordinates=co
        add(f,code,g,(right-left)*sx+lsb+rsb)
    original=f.getBestCmap()
    for cy,latin in CYRILLIC_IDENTICAL.items():copy_glyph(f,ord(cy),original[ord(latin)])
    # Uppercase UI transforms turn the micro sign into Greek capital mu.
    # Its drawing is the master's M; preserve an existing encoded master.
    if 0x039C not in original:copy_glyph(f,0x039C,original[ord('M')])
    return f


def accent(p, kind, center, y, size, below=False):
    t=size*.24
    if kind in ['0300','0301','030B']:
        direction=-1 if kind=='0300' else 1
        line=lambda x: stem(p,x-direction*size*.24,y,x+direction*size*.22,y+size*.58,t)
        line(center)
        if kind=='030B':line(center+size*.48)
    elif kind in ['0302','030C','0306','0311']:
        down=kind in ['030C','0306']
        points=[(center-size*.48,y+(size*.45 if down else 0)),(center,y+(0 if down else size*.45)),(center+size*.48,y+(size*.45 if down else 0))]
        for a,b in zip(points,points[1:]):stem(p,*a,*b,t)
    elif kind=='0308':
        for dx in [-.3,.3]:rect(p,center+size*dx-t/2,y,center+size*dx+t/2,y+t,t*.12)
    elif kind in ['0307','0323']:
        rect(p,center-t/2,y,center+t/2,y+t,t*.12)
    elif kind in ['0304','0331','0332']:
        rect(p,center-size*.45,y,center+size*.45,y+t*.75)
    elif kind=='030A':ring(p,center-size*.27,y,center+size*.27,y+size*.54,t*.66,size*.15)
    elif kind=='0303':
        pts=[(center-size*.5,y),(center-size*.22,y+size*.25),(center+size*.22,y),(center+size*.5,y+size*.25)]
        for a,b in zip(pts,pts[1:]):stem(p,*a,*b,t*.8)
    elif kind in ['0327','0328']:
        pts=[(center,y+size*.65),(center-size*.18,y+size*.30),(center+size*.10,y+size*.10),(center+size*.3,y+size*.28)]
        for a,b in zip(pts,pts[1:]):stem(p,*a,*b,t*.75)
    elif kind in ['0309','031B']:
        pts=[(center-size*.18,y+size*.48),(center+size*.18,y+size*.48),(center+size*.25,y+size*.22),(center,y)]
        for a,b in zip(pts,pts[1:]):stem(p,*a,*b,t*.78)
    else:return False
    return True


def draw_accent(font, pen, code, center, y, size, below=False):
    # Reuse the English master's actual accents at its actual weight. Fixed
    # geometric accents were too thin in bold and too heavy in light faces.
    names={0x300:'grave',0x301:'acute',0x302:'circumflex',0x303:'tilde',
           0x304:'macron',0x306:'breve',0x307:'dotaccent',0x308:'dieresis',
           0x30A:'ring',0x30B:'hungarumlaut',0x30C:'caron',0x327:'cedilla',0x328:'ogonek'}
    name=font.getBestCmap().get(code)
    if not name or name.startswith('mdx'):
        name=names.get(code)
    if name and name in font['glyf']:
        b=bounds(font,name)
        if b:
            component(font,pen,name,(1,0,0,1,center-(b[0]+b[2])/2,y-b[1]))
            return b[3]-b[1]
    return size*.58 if accent(pen,f'{code:04X}',center,y,size,below) else None


def accents(font):
    # Unicode decompositions place each language's accent on the actual master
    # letter, rather than importing another Latin typeface for accented text.
    for code in list(range(0xC0,0x250))+list(range(0x400,0x460))+list(range(0x1E00,0x1F00)):
        cm=font.getBestCmap()
        if code in cm:continue
        parts=ud.normalize('NFD',chr(code))
        if len(parts)<2 or ord(parts[0]) not in cm or not all(ud.combining(c) for c in parts[1:]):continue
        name=cm[ord(parts[0])];w=font['hmtx'][name][0]
        p=TTGlyphPen(None);component(font,p,name)
        b=bounds(font,name)
        if b is None:continue
        size=font['OS/2'].sCapHeight*.21;center=(b[0]+b[2])/2
        top=b[3]+size*.27;bottom=b[1]-size*.72
        ok=True
        for mark in parts[1:]:
            is_below=ud.combining(mark) in [202,220]
            is_horn=ord(mark)==0x31B
            y=bottom if is_below else top
            x=b[2]+size*.14 if is_horn else center
            if is_horn:y=b[3]-size*.20
            height=draw_accent(font,p,ord(mark),x,y,size,is_below)
            if height is None:ok=False;break
            if is_below:bottom-=height+size*.14
            elif not is_horn:top+=height+size*.14
        if ok:add(font,code,p.glyph(),w)
    # Non-decomposing European letters used by supported locales.
    for code,base in [(0x141,'L'),(0x142,'l'),(0x110,'D'),(0x111,'d'),(0x131,'i')]:
        cm=font.getBestCmap()
        if code in cm:continue
        name=cm[ord(base)];w=font['hmtx'][name][0];p=TTGlyphPen(None)
        if code==0x131:
            # Dotless i uses the lowercase l stem cropped to x-height.
            name=cm[ord('l')];b=bounds(font,name)
            component(font,p,name,(1,0,0,font['OS/2'].sxHeight/b[3],0,0))
        else:
            component(font,p,name);h=font['OS/2'].sxHeight
            stem(p,w*.12,h*.44,w*.75,h*.74,font['OS/2'].sCapHeight*.07)
        add(font,code,p.glyph(),w)
    # Decomposed input (including the Unicode lowercase form of Turkish İ)
    # must not escape to a system font for an otherwise matching accent.
    size=font['OS/2'].sCapHeight*.21
    for code in [0x300,0x301,0x302,0x303,0x304,0x306,0x307,0x308,0x309,0x30A,0x30B,0x30C,0x311,0x31B,0x323,0x327,0x328,0x331]:
        if code in font.getBestCmap():continue
        p=TTGlyphPen(None)
        below=ud.combining(chr(code)) in [202,220]
        draw_accent(font,p,code,0,-size*.72 if below else font['OS/2'].sCapHeight+size*.27,size,below)
        add(font,code,p.glyph(),0)
    if 0xB7 not in font.getBestCmap():
        name=font.getBestCmap()[ord('.')];b=bounds(font,name);p=TTGlyphPen(None)
        component(font,p,name,(1,0,0,1,0,font['OS/2'].sxHeight/2-(b[1]+b[3])/2))
        add(font,0xB7,p.glyph(),font['hmtx'][name][0])
    return font


class FacetPen(BasePen):
    """Replace the centre of a curved corner with a clean, shallow bevel.

    End points stay exact so Arabic joins and mark anchors are unchanged.
    This edits outlines, not a browser transform or a different fallback font.
    """
    def __init__(self,glyphs,out):super().__init__(glyphs);self.out=out
    def _moveTo(self,p):self.out.moveTo(p)
    def _lineTo(self,p):self.out.lineTo(p)
    def _closePath(self):self.out.closePath()
    def _endPath(self):self.out.endPath()
    def _qCurveToOne(self,p1,p2):
        p0=self._getCurrentPoint()
        def mix(a,b,t):return tuple(x+(y-x)*t for x,y in zip(a,b))
        def point(t):return mix(mix(p0,p1,t),mix(p1,p2,t),t)
        # Tiny bowls/diacritics need their original optical correction.
        area=abs((p1[0]-p0[0])*(p2[1]-p0[1])-(p1[1]-p0[1])*(p2[0]-p0[0]))
        if area<160 or math.dist(p0,p2)<28:
            self.out.qCurveTo(p1,p2);return
        a,b=.22,.78
        self.out.lineTo(point(a))
        self.out.lineTo(point(b))
        self.out.lineTo(p2)
    def _curveToOne(self,p1,p2,p3):
        raise ValueError('Only quadratic outline masters are supported')


def simplify_options():
    o=subset.Options()
    o.hinting=False;o.recalc_timestamp=False;o.layout_features=['*']
    o.name_IDs=['*'];o.name_legacy=True;o.name_languages=['*']
    o.notdef_outline=True
    return o


def donor(name,weight,unicodes,style):
    recipe=''.join(inspect.getsource(fn) for fn in [donor,FacetPen,simplify_options])+fonttools_version
    revision=hashlib.sha256(recipe.encode()+str(sorted(unicodes)).encode()+(CACHE/(name+'.ttf')).read_bytes()).hexdigest()[:10]
    key=f'{name}-{weight}-{style}-{revision}'
    path=OUT/(key+'.ttf')
    if path.exists():return path
    f=TTFont(CACHE/(name+'.ttf'),recalcTimestamp=False)
    s=subset.Subsetter(options=simplify_options());s.populate(unicodes=unicodes);s.subset(f)
    if 'fvar' in f:
        limits={a.axisTag:min(a.maxValue,max(a.minValue,weight if a.axisTag=='wght' else a.defaultValue)) for a in f['fvar'].axes}
        if 'wdth' in limits:limits['wdth']=90 if style=='ui' else 105
        f=instantiateVariableFont(f,limits,inplace=True)
    if f['head'].unitsPerEm!=1000:scale_upem(f,1000)
    # Preserve professionally designed curves, optical corrections and shaping
    # in complex scripts. Global faceting damages small joins and counters.
    if name in ['japanese','korean']:
        # Han has distinct Japanese and Korean drawings. Keep these as explicit
        # JAN/KOR localized forms, not competing defaults for Chinese glyphs.
        for tag in ['GSUB','GPOS']:
            if tag not in f:continue
            records=f[tag].table.ScriptList.ScriptRecord
            records[:]=[s for s in records if s.ScriptTag!='DFLT']
            if not any(s.ScriptTag=='hani' for s in records):
                record=otTables.ScriptRecord();record.ScriptTag='hani';record.Script=otTables.Script()
                record.Script.DefaultLangSys=None;record.Script.LangSysRecord=[];record.Script.LangSysCount=0
                records.append(record);records.sort(key=lambda s:s.ScriptTag)
            for script in records:
                if script.ScriptTag!='hani':continue
                language='JAN ' if name=='japanese' else 'KOR '
                if not any(l.LangSysTag==language for l in script.Script.LangSysRecord):
                    localized=otTables.LangSysRecord();localized.LangSysTag=language
                    localized.LangSys=copy.deepcopy(script.Script.DefaultLangSys)
                    if localized.LangSys is None:
                        localized.LangSys=otTables.LangSys();localized.LangSys.LookupOrder=None
                        localized.LangSys.ReqFeatureIndex=0xFFFF;localized.LangSys.FeatureIndex=[];localized.LangSys.FeatureCount=0
                    script.Script.LangSysRecord.append(localized)
                script.Script.LangSysCount=len(script.Script.LangSysRecord)
                script.Script.DefaultLangSys=None
            f[tag].table.ScriptList.ScriptCount=len(records)
    for tag in ['DSIG','STAT','vhea','vmtx','VORG']:
        if tag in f:del f[tag]
    f['head'].created=f['head'].modified=FIXED_TIME
    f.save(path)
    return path


def corpus():
    chars=set()
    cat=json.loads((WEB/'languages.json').read_text('utf-8'))
    for lang in cat['languages']:
        values=json.loads((WEB/'i18n'/(lang['code']+'.json')).read_text('utf-8'))
        text=''.join(values.values())+lang['native_name']
        chars.update(map(ord,text+text.upper()+text.lower()))
    return chars


def rename(f,family,weight,copyrights):
    styles={300:'Light',400:'Regular',500:'Medium',600:'SemiBold',700:'Bold',900:'Black'}
    style=styles[weight]
    table=f['name']
    for n in [1,2,3,4,6,16,17]:table.removeNames(nameID=n)
    values={1:family,2:style,3:f'Multidex 1.001 {family} {weight}',4:family+' '+style,
            6:family.replace(' ','')+'-'+style,16:family,17:style,5:'Version 1.001',
            0:'\n'.join(copyrights),13:'SIL Open Font License 1.1; see bundled OFL notices.',14:'https://openfontlicense.org/'}
    for n,value in values.items():
        table.setName(value,n,3,1,0x409)
    f['OS/2'].usWeightClass=weight


def hint(path):
    # Use shared blue zones for our embedded hinting so mixed Latin/Cyrillic
    # labels align. Separate glyph IDs above also protect Latin labels when
    # a renderer ignores these instructions and forces its own auto-hinter.
    font=TTFont(path,recalcTimestamp=False,recalcBBoxes=False)
    ids=sorted({font.getGlyphID(name) for code,name in font.getBestCmap().items()
                if code<0x250 or 0x300<=code<0x500 or 0x1E00<=code<0x1F00})
    control=path.with_suffix('.hinting.txt')
    control.write_text('latn dflt @ '+', '.join(map(str,ids))+'\n',encoding='ascii')
    target=path.with_suffix('.hinted.ttf')
    # CJK is outside this hinter's supported scripts; preserve its outlines
    # with scaling, instead of generating guessed generic stem instructions.
    subprocess.run([sys.executable,'-m','ttfautohint','--no-info','--fallback-scaling',
                    '--control-file',str(control),str(path),str(target)],check=True)
    target.replace(path)


def build(family,weight,chars):
    f=TTFont(CACHE/f'{family}-{weight}.ttf',recalcTimestamp=False)
    metrics=(copy.deepcopy(f['hhea']),copy.deepcopy(f['OS/2']))
    original_cmap=dict(f.getBestCmap())
    cyrillic(f,family);accents(f)
    style='display' if family=='orbitron' else 'ui'
    OUT.mkdir(parents=True,exist_ok=True)
    base=OUT/f'{family}-{weight}-base.ttf';f.save(base)
    core=set(f.getBestCmap())
    # Fullwidth punctuation in translated labels must use the same CJK face,
    # not a platform-dependent fallback for parentheses/commas/colons.
    fullwidth_punctuation={c for c in chars if 0xFF00<=c<0xFF60 and ud.category(chr(c)).startswith('P')}
    han={c for c in chars if 0x3400<=c<=0x9FFF}|set(map(ord,'骨直令返過語器'))|fullwidth_punctuation
    scripts=[('arabic',set(range(0x600,0x700))|set(range(0x750,0x780))|set(range(0x8A0,0x900))),
             ('bengali',set(range(0x980,0xA00))),
             (f'thai-{min(700,weight)}',set(range(0xE00,0xE80))),
             ('han',han|set(range(0x3000,0x3040))),
             ('japanese',han|set(range(0x3040,0x3100))),
             ('korean',han|{c for c in chars if 0xAC00<=c<=0xD7A3}|set(range(0x1100,0x1200))|set(range(0x3130,0x3190)))]
    if family=='orbitron':scripts.append(('rajdhani-'+str(min(700,weight)),set(range(0x900,0x980))|set(range(0xA8E0,0xA900))))
    paths=[base]
    for name,unicode in scripts:paths.append(donor(name,weight,unicode-core,style))
    merged=Merger().merge([str(p) for p in paths])
    if 'GDEF' in merged and merged['GDEF'].table.GlyphClassDef:
        for code,name in merged.getBestCmap().items():
            if name.startswith('mdx') and 0x300<=code<0x370:
                merged['GDEF'].table.GlyphClassDef.classDefs[name]=3
    # Adding glyphs must not move existing Latin UI baselines/line boxes.
    for attr in ['ascent','descent','lineGap']:setattr(merged['hhea'],attr,getattr(metrics[0],attr))
    for attr in ['sTypoAscender','sTypoDescender','sTypoLineGap','sxHeight','sCapHeight']:
        setattr(merged['OS/2'],attr,getattr(metrics[1],attr))
    merged['OS/2'].fsSelection |= 1<<7
    merged['head'].created=merged['head'].modified=FIXED_TIME
    merged['head'].fontRevision=1.001
    merged.recalcTimestamp=False
    copyrights=[]
    for p in paths:
        copyright=TTFont(p)['name'].getDebugName(0)
        if copyright and copyright not in copyrights:copyrights.append(copyright)
    copyrights.append(TTFont(CACHE/'exo2.ttf')['name'].getDebugName(0))
    copyrights.append('Multidex extensions and geometric drawings Copyright 2026 Quardexus; OFL-1.1.')
    rename(merged,'Multidex Display' if family=='orbitron' else 'Multidex UI',weight,copyrights)
    # Glyph origins/cmap must still bind every original character identically.
    if any(merged.getBestCmap().get(c)!=n for c,n in original_cmap.items()):
        raise ValueError('The merge replaced an original glyph mapping')
    # Some source masters use tight curve bounds rather than control-point
    # bounds (e.g. Rajdhani's asterisk). A generic recalculation changes their
    # phantom-point origin despite identical coordinates and advances. Compute
    # new maxp/bounds once, then retain the original glyph bounds verbatim.
    master=TTFont(CACHE/f'{family}-{weight}.ttf')
    assert merged.getGlyphOrder()[:len(master.getGlyphOrder())]==master.getGlyphOrder()
    serialized=BytesIO();merged.save(serialized)
    merged=TTFont(BytesIO(serialized.getvalue()),recalcTimestamp=False)
    # A format-3 post table can regenerate names on reload; IDs stay fixed.
    for index,name in enumerate(master.getGlyphOrder()):
        source=master['glyf'][name];dest=merged['glyf'][merged.getGlyphOrder()[index]]
        for attr in ['xMin','yMin','xMax','yMax']:
            if hasattr(source,attr):setattr(dest,attr,getattr(source,attr))
    # The cloned Cyrillic drawings need the same stored bounds as the Latin
    # originals, including after the merger's generic bounds recalculation.
    for cy,latin in CYRILLIC_IDENTICAL.items():
        source=master['glyf'][master.getBestCmap()[ord(latin)]]
        dest=merged['glyf'][merged.getBestCmap()[ord(cy)]]
        for attr in ['xMin','yMin','xMax','yMax']:
            if hasattr(source,attr):setattr(dest,attr,getattr(source,attr))
    merged.recalcBBoxes=False
    target=OUT/f'{family}-{weight}.ttf'
    merged.save(target)
    hint(target)
    print(target.name,len(merged.getBestCmap()),'characters',target.stat().st_size,'bytes',flush=True)
    return target


def verify_sources():
    manifest=json.loads(Path(__file__).with_name('sources.json').read_text('utf-8'))
    for name,record in manifest.items():
        data=(CACHE/name).read_bytes()
        if hashlib.sha256(data).hexdigest()!=record['sha256']:raise ValueError('Invalid source '+name)


if __name__=='__main__':
    parser=argparse.ArgumentParser();parser.add_argument('--family',choices=['orbitron','rajdhani']);parser.add_argument('--weight',type=int)
    args=parser.parse_args();verify_sources();chars=corpus()
    for fam,weights in [('orbitron',[400,700,900]),('rajdhani',[300,400,500,600,700])]:
        if args.family and fam!=args.family:continue
        for weight in weights:
            if args.weight and weight!=args.weight:continue
            build(fam,weight,chars)
