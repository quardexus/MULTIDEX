# ══════════════════════════════════════════════════════════════════════════════
#  QUARDEXUS — MDX app icon generator ─────────────────────────────────────────
#  Renders the "MDX" lettermark exactly as the collapsed sidebar draws it
#  (assets/style.css: .sidebar.side-compact .brand-title--short) and emits the
#  Windows .ico plus the webapp favicons. Run it whenever the brand mark or the
#  bundled Orbitron face changes; it is a resource step, not a build step.
#
#      powershell -ExecutionPolicy Bypass -File scripts/make-icon.ps1
#
#  Design values are mirrored from style.css and must stay in sync:
#      font          Orbitron 700 (assets/fonts/orbitron-700.ttf)
#      glyph fill    #ffffff
#      glow          #00f7ff  (text-shadow 0 0 12px var(--neon-1))
#      tile          #030509  (--bg), 1px rgba(0,247,255,.12) (--border)
#      tracking      .08em    (.side-compact .brand-title--short letter-spacing)
# ══════════════════════════════════════════════════════════════════════════════

$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Drawing

# text-shadow needs a real blur; sampling glyph copies on a ring leaves a visible
# stepped halo. Alpha is the only channel blurred — the glow is monochrome, so
# averaging RGB toward transparent black would just dim it into grey.
Add-Type -ReferencedAssemblies System.Drawing -TypeDefinition @'
using System;
using System.Drawing;
using System.Drawing.Imaging;
using System.Runtime.InteropServices;

public static class Bloom {
    public static void BlurAlpha(Bitmap bmp, int radius, int passes, byte cr, byte cg, byte cb) {
        if (radius < 1) return;
        int w = bmp.Width, h = bmp.Height;
        BitmapData data = bmp.LockBits(new Rectangle(0, 0, w, h),
            ImageLockMode.ReadWrite, PixelFormat.Format32bppArgb);
        int stride = data.Stride;
        byte[] buf = new byte[stride * h];
        Marshal.Copy(data.Scan0, buf, 0, buf.Length);

        float[] src = new float[w * h];
        for (int y = 0; y < h; y++)
            for (int x = 0; x < w; x++)
                src[y * w + x] = buf[y * stride + x * 4 + 3];
        float[] dst = new float[w * h];

        for (int p = 0; p < passes; p++) {
            for (int y = 0; y < h; y++) {
                for (int x = 0; x < w; x++) {
                    int x0 = Math.Max(0, x - radius), x1 = Math.Min(w - 1, x + radius);
                    float sum = 0;
                    for (int xx = x0; xx <= x1; xx++) sum += src[y * w + xx];
                    dst[y * w + x] = sum / (x1 - x0 + 1);
                }
            }
            for (int x = 0; x < w; x++) {
                for (int y = 0; y < h; y++) {
                    int y0 = Math.Max(0, y - radius), y1 = Math.Min(h - 1, y + radius);
                    float sum = 0;
                    for (int yy = y0; yy <= y1; yy++) sum += dst[yy * w + x];
                    src[y * w + x] = sum / (y1 - y0 + 1);
                }
            }
        }

        for (int y = 0; y < h; y++) {
            for (int x = 0; x < w; x++) {
                int i = y * stride + x * 4;
                float a = src[y * w + x];
                buf[i] = cb; buf[i + 1] = cg; buf[i + 2] = cr;
                buf[i + 3] = (byte)(a < 0 ? 0 : (a > 255 ? 255 : a));
            }
        }
        Marshal.Copy(buf, 0, data.Scan0, buf.Length);
        bmp.UnlockBits(data);
    }
}
'@

$appRoot   = Split-Path -Parent $PSScriptRoot
$fontPath  = Join-Path $appRoot 'internal\web\webapp\assets\fonts\orbitron-700.ttf'
if (-not (Test-Path $fontPath)) {
    $fontPath = Join-Path $appRoot '.release-deps\font-build\orbitron-700.ttf'
}
$icoOut    = Join-Path $appRoot 'cmd\app\resource\multidex.ico'
$trayOut   = Join-Path $appRoot 'internal\webview\tray-icon.png'
$webAssets = Join-Path $appRoot 'internal\web\webapp\assets'

if (-not (Test-Path $fontPath)) { throw "Orbitron face not found: $fontPath" }

$MARK      = 'MDX'
$TRACKING  = 0.08          # em, letter-spacing from the compact brand title
$FILL      = [System.Drawing.Color]::FromArgb(255, 255, 255, 255)
$GLOW      = [System.Drawing.Color]::FromArgb(0, 247, 255)
$TILE      = [System.Drawing.Color]::FromArgb(255, 3, 5, 9)
$BORDER    = [System.Drawing.Color]::FromArgb(31, 0, 247, 255)   # ~.12 alpha
$WIDTH_PCT = 0.76          # mark width relative to the icon edge

$fonts = New-Object System.Drawing.Text.PrivateFontCollection
$fonts.AddFontFile($fontPath)
$family = $fonts.Families[0]

$fmt = [System.Drawing.StringFormat]::GenericTypographic.Clone()
$fmt.FormatFlags = $fmt.FormatFlags -bor [System.Drawing.StringFormatFlags]::MeasureTrailingSpaces

# Tracked width of the mark at a given em size, plus the per-glyph advances.
function Measure-Mark($g, $font, $emSize) {
    $advances = @()
    $total = 0.0
    foreach ($ch in $MARK.ToCharArray()) {
        $w = $g.MeasureString([string]$ch, $font, [System.Drawing.PointF]::Empty, $fmt).Width
        $advances += $w
        $total += $w
    }
    # letter-spacing applies after every glyph in CSS, including the last one,
    # but the trailing space is not painted — drop it so the mark stays centred.
    $total += ($MARK.Length - 1) * $emSize * $TRACKING
    return @{ Total = $total; Advances = $advances }
}

function New-MarkBitmap([int]$size) {
    $bmp = New-Object System.Drawing.Bitmap($size, $size, [System.Drawing.Imaging.PixelFormat]::Format32bppArgb)
    $g = [System.Drawing.Graphics]::FromImage($bmp)
    $g.SmoothingMode     = [System.Drawing.Drawing2D.SmoothingMode]::AntiAlias
    $g.TextRenderingHint = [System.Drawing.Text.TextRenderingHint]::AntiAlias
    $g.InterpolationMode = [System.Drawing.Drawing2D.InterpolationMode]::HighQualityBicubic

    # ── tile ──────────────────────────────────────────────────────────────────
    $radius = [Math]::Max(2, [int]($size * 0.18))
    $path = New-Object System.Drawing.Drawing2D.GraphicsPath
    $d = $radius * 2
    $path.AddArc(0, 0, $d, $d, 180, 90)
    $path.AddArc($size - $d - 1, 0, $d, $d, 270, 90)
    $path.AddArc($size - $d - 1, $size - $d - 1, $d, $d, 0, 90)
    $path.AddArc(0, $size - $d - 1, $d, $d, 90, 90)
    $path.CloseFigure()
    $g.FillPath((New-Object System.Drawing.SolidBrush($TILE)), $path)

    # The hairline border and the bloom vanish into mush below 24 px, where the
    # three glyphs need every pixel of contrast they can get.
    $detailed = $size -ge 24
    if ($detailed) {
        $g.DrawPath((New-Object System.Drawing.Pen($BORDER, [single]([Math]::Max(1, $size / 64)))), $path)
    }

    # ── fit the mark ──────────────────────────────────────────────────────────
    $target = $size * $WIDTH_PCT
    $em = $size * 0.5
    for ($i = 0; $i -lt 24; $i++) {
        $m = Measure-Mark $g (New-Object System.Drawing.Font($family, [single]$em, [System.Drawing.FontStyle]::Bold, [System.Drawing.GraphicsUnit]::Pixel)) $em
        if ([Math]::Abs($m.Total - $target) -lt 0.5) { break }
        $em = $em * ($target / [Math]::Max($m.Total, 0.001))
    }
    $font = New-Object System.Drawing.Font($family, [single]$em, [System.Drawing.FontStyle]::Bold, [System.Drawing.GraphicsUnit]::Pixel)
    $m = Measure-Mark $g $font $em
    $track = $em * $TRACKING

    $x0 = ($size - $m.Total) / 2.0
    $lineH = $g.MeasureString($MARK, $font, [System.Drawing.PointF]::Empty, $fmt).Height
    $y0 = ($size - $lineH) / 2.0

    # Glyph painter shared by the glow layer and the final white pass, so the
    # bloom can never drift out of register with the letters it belongs to.
    $paint = {
        param($gfx, $brush, $dy)
        $x = $x0
        foreach ($idx in 0..($MARK.Length - 1)) {
            $gfx.DrawString([string]$MARK[$idx], $font, $brush,
                (New-Object System.Drawing.PointF([single]$x, [single]($y0 + $dy))), $fmt)
            $x += $m.Advances[$idx] + $track
        }
    }

    # ── neon bloom: glyphs on their own layer, blurred, composited twice ──────
    if ($detailed) {
        $glowLayer = New-Object System.Drawing.Bitmap($size, $size, [System.Drawing.Imaging.PixelFormat]::Format32bppArgb)
        $gg = [System.Drawing.Graphics]::FromImage($glowLayer)
        $gg.SmoothingMode     = [System.Drawing.Drawing2D.SmoothingMode]::AntiAlias
        $gg.TextRenderingHint = [System.Drawing.Text.TextRenderingHint]::AntiAlias
        & $paint $gg (New-Object System.Drawing.SolidBrush($GLOW)) 0.0
        $gg.Dispose()

        # CSS blur 12px on 11px type ≈ 1.1em spread; a triple box pass with
        # r ≈ 0.13em lands close to that Gaussian without a real convolution.
        $radius = [Math]::Max(1, [int][Math]::Round($em * 0.13))
        [Bloom]::BlurAlpha($glowLayer, $radius, 3, $GLOW.R, $GLOW.G, $GLOW.B)

        # Two passes: the blur flattens peak alpha, and one composite reads as
        # grey haze rather than as light coming off the glyphs.
        $g.DrawImage($glowLayer, 0, 0, $size, $size)
        $g.DrawImage($glowLayer, 0, 0, $size, $size)
        $glowLayer.Dispose()
    }

    & $paint $g (New-Object System.Drawing.SolidBrush($FILL)) 0.0

    $g.Dispose()
    return $bmp
}

# Small tray/title-bar mark: a single crisp Orbitron glyph ("M", "D", or "X")
# with the same white core and #00f7ff neon halo on a full-bleed #030509 tile,
# rendered at 4x supersampling so the 16 px Windows tray icon stays legible
# and vibrant instead of grey haze. Em-size and baseline always come from "M"
# so animated M -> D -> X transitions share identical height and never jitter.
function New-TrayMarkBitmap([int]$outSize, [double]$widthPct = 0.50, [int]$borderAlpha = 0, [int]$glowPasses = 2, [string]$glyph = 'M') {
    $scale = if ($outSize -lt 64) { 4 } else { 1 }
    $size = $outSize * $scale
    $bmp = New-Object System.Drawing.Bitmap($size, $size, [System.Drawing.Imaging.PixelFormat]::Format32bppArgb)
    $g = [System.Drawing.Graphics]::FromImage($bmp)
    $g.SmoothingMode     = [System.Drawing.Drawing2D.SmoothingMode]::AntiAlias
    $g.TextRenderingHint = [System.Drawing.Text.TextRenderingHint]::AntiAlias
    $g.InterpolationMode = [System.Drawing.Drawing2D.InterpolationMode]::HighQualityBicubic
    $g.PixelOffsetMode   = [System.Drawing.Drawing2D.PixelOffsetMode]::HighQuality

    # Match the desktop icon's proportional corner radius (0.18 * size) with full-bleed dark tile.
    $radius = [single]($size * 0.18)
    $path = New-Object System.Drawing.Drawing2D.GraphicsPath
    $d = $radius * 2
    $path.AddArc(0, 0, $d, $d, 180, 90)
    $path.AddArc($size - $d, 0, $d, $d, 270, 90)
    $path.AddArc($size - $d, $size - $d, $d, $d, 0, 90)
    $path.AddArc(0, $size - $d, $d, $d, 90, 90)
    $path.CloseFigure()
    $g.FillPath((New-Object System.Drawing.SolidBrush($TILE)), $path)
    $path.Dispose()

    if ($borderAlpha -gt 0) {
        $borderColor = [System.Drawing.Color]::FromArgb($borderAlpha, $GLOW.R, $GLOW.G, $GLOW.B)
        $penWidth = [single]($scale * 0.85)
        $bPath = New-Object System.Drawing.Drawing2D.GraphicsPath
        $bi = $penWidth / 2.0
        $bd = [Math]::Max(2.0, $d - $penWidth)
        $bPath.AddArc($bi, $bi, $bd, $bd, 180, 90)
        $bPath.AddArc($size - $bd - $bi, $bi, $bd, $bd, 270, 90)
        $bPath.AddArc($size - $bd - $bi, $size - $bd - $bi, $bd, $bd, 0, 90)
        $bPath.AddArc($bi, $size - $bd - $bi, $bd, $bd, 90, 90)
        $bPath.CloseFigure()
        $g.DrawPath((New-Object System.Drawing.Pen($borderColor, $penWidth)), $bPath)
        $bPath.Dispose()
    }

    $target = $size * $widthPct
    $em = $size * 0.55
    for ($i = 0; $i -lt 24; $i++) {
        $probe = New-Object System.Drawing.Font($family, [single]$em, [System.Drawing.FontStyle]::Bold, [System.Drawing.GraphicsUnit]::Pixel)
        $w = $g.MeasureString('M', $probe, [System.Drawing.PointF]::Empty, $fmt).Width
        $probe.Dispose()
        if ([Math]::Abs($w - $target) -lt 0.3) { break }
        $em = $em * ($target / [Math]::Max($w, 0.001))
    }

    $refPath = New-Object System.Drawing.Drawing2D.GraphicsPath
    $refPath.AddString('M', $family, [int][System.Drawing.FontStyle]::Bold, [single]$em, [System.Drawing.PointF]::Empty, $fmt)
    $refBounds = $refPath.GetBounds()
    $refPath.Dispose()

    $gp = New-Object System.Drawing.Drawing2D.GraphicsPath
    $gp.AddString($glyph, $family, [int][System.Drawing.FontStyle]::Bold, [single]$em, [System.Drawing.PointF]::Empty, $fmt)
    $bounds = $gp.GetBounds()
    $dx = ($size - $bounds.Width) / 2.0 - $bounds.X
    $dy = ($size - $refBounds.Height) / 2.0 - $refBounds.Y
    $mat = New-Object System.Drawing.Drawing2D.Matrix
    $mat.Translate([single]$dx, [single]$dy)
    $gp.Transform($mat)
    $mat.Dispose()

    $glowLayer = New-Object System.Drawing.Bitmap($size, $size, [System.Drawing.Imaging.PixelFormat]::Format32bppArgb)
    $gg = [System.Drawing.Graphics]::FromImage($glowLayer)
    $gg.SmoothingMode = [System.Drawing.Drawing2D.SmoothingMode]::AntiAlias
    $gg.FillPath((New-Object System.Drawing.SolidBrush($GLOW)), $gp)
    $gg.Dispose()

    $blurR = [Math]::Max(2, [int][Math]::Round($em * 0.13))
    [Bloom]::BlurAlpha($glowLayer, $blurR, 3, $GLOW.R, $GLOW.G, $GLOW.B)
    for ($p = 0; $p -lt $glowPasses; $p++) {
        $g.DrawImage($glowLayer, 0, 0, $size, $size)
    }
    $glowLayer.Dispose()

    $g.FillPath((New-Object System.Drawing.SolidBrush($FILL)), $gp)
    $gp.Dispose()
    $g.Dispose()

    if ($scale -eq 1) { return $bmp }
    $small = New-Object System.Drawing.Bitmap($outSize, $outSize, [System.Drawing.Imaging.PixelFormat]::Format32bppArgb)
    $sg = [System.Drawing.Graphics]::FromImage($small)
    $sg.InterpolationMode = [System.Drawing.Drawing2D.InterpolationMode]::HighQualityBicubic
    $sg.PixelOffsetMode   = [System.Drawing.Drawing2D.PixelOffsetMode]::HighQuality
    # TileFlipXY prevents HighQualityBicubic from sampling transparent black outside
    # the source bounds, keeping all four outer edges solid opaque (A=255) to the limit.
    $ia = New-Object System.Drawing.Imaging.ImageAttributes
    $ia.SetWrapMode([System.Drawing.Drawing2D.WrapMode]::TileFlipXY)
    $sg.DrawImage($bmp, (New-Object System.Drawing.Rectangle(0, 0, $outSize, $outSize)), 0, 0, $size, $size, [System.Drawing.GraphicsUnit]::Pixel, $ia)
    $ia.Dispose()
    $sg.Dispose()
    $bmp.Dispose()
    return $small
}

# Classic DIB payload for one icon entry: BITMAPINFOHEADER with a doubled height,
# bottom-up BGRA rows, then an all-zero AND mask (32bpp icons key off alpha).
# PNG entries are legal since Vista but render blank on some shell surfaces, so
# only the 256 px entry uses PNG — that is what stock icon editors emit too.
function Get-DibBytes($bmp) {
    $w = $bmp.Width; $h = $bmp.Height
    $data = $bmp.LockBits(
        (New-Object System.Drawing.Rectangle(0, 0, $w, $h)),
        [System.Drawing.Imaging.ImageLockMode]::ReadOnly,
        [System.Drawing.Imaging.PixelFormat]::Format32bppArgb)
    $stride = $data.Stride
    $raw = New-Object byte[] ($stride * $h)
    [System.Runtime.InteropServices.Marshal]::Copy($data.Scan0, $raw, 0, $raw.Length)
    $bmp.UnlockBits($data)

    $maskStride = [int][Math]::Floor(($w + 31) / 32) * 4
    $out = New-Object byte[] (40 + $w * $h * 4 + $maskStride * $h)

    [BitConverter]::GetBytes([UInt32]40).CopyTo($out, 0)      # biSize
    [BitConverter]::GetBytes([Int32]$w).CopyTo($out, 4)       # biWidth
    [BitConverter]::GetBytes([Int32]($h * 2)).CopyTo($out, 8) # biHeight: image + mask
    [BitConverter]::GetBytes([UInt16]1).CopyTo($out, 12)      # biPlanes
    [BitConverter]::GetBytes([UInt16]32).CopyTo($out, 14)     # biBitCount
    [BitConverter]::GetBytes([UInt32]($w * $h * 4)).CopyTo($out, 20) # biSizeImage

    for ($y = 0; $y -lt $h; $y++) {
        [Array]::Copy($raw, $y * $stride, $out, 40 + ($h - 1 - $y) * $w * 4, $w * 4)
    }
    # Comma-wrap: a bare return unrolls the array into the pipeline and the
    # caller gets Object[], which BinaryWriter.Write resolves to its single-byte
    # overload — that is how the first cut produced a 125-byte .ico.
    return ,$out
}

# ── render every size, keep both encodings for the .ico ───────────────────────
$sizes    = @(16, 24, 32, 48, 64, 128, 256)
$pngs     = @{}
$payloads = @{}
foreach ($size in $sizes) {
    $bmp = if ($size -le 16) { New-TrayMarkBitmap $size 0.50 0 2 } else { New-MarkBitmap $size }
    $ms = New-Object System.IO.MemoryStream
    $bmp.Save($ms, [System.Drawing.Imaging.ImageFormat]::Png)
    $pngs[$size] = $ms.ToArray()
    $ms.Dispose()
    $payloads[$size] = if ($size -ge 256) { $pngs[$size] } else { Get-DibBytes $bmp }
    $bmp.Dispose()
    $kind = if ($size -ge 256) { 'png' } else { 'dib' }
    Write-Host ("  rendered {0}x{0}  ({1}, {2} bytes)" -f $size, $kind, $payloads[$size].Length)
}

# ── assemble a PNG-payload .ico (Vista+ reads PNG entries natively) ───────────
$icoDir = Split-Path -Parent $icoOut
if (-not (Test-Path $icoDir)) { New-Item -ItemType Directory -Force -Path $icoDir | Out-Null }

$ico = New-Object System.IO.MemoryStream
$bw = New-Object System.IO.BinaryWriter($ico)
$bw.Write([UInt16]0)                 # reserved
$bw.Write([UInt16]1)                 # type: icon
$bw.Write([UInt16]$sizes.Count)
$offset = 6 + 16 * $sizes.Count
foreach ($size in $sizes) {
    $bytes = $payloads[$size]
    # 256 is stored as 0 in the directory entry.
    $dim = if ($size -ge 256) { 0 } else { $size }
    $bw.Write([Byte]$dim)            # width
    $bw.Write([Byte]$dim)            # height
    $bw.Write([Byte]0)               # palette entries
    $bw.Write([Byte]0)               # reserved
    $bw.Write([UInt16]1)             # colour planes
    $bw.Write([UInt16]32)            # bits per pixel
    $bw.Write([UInt32]$bytes.Length)
    $bw.Write([UInt32]$offset)
    $offset += $bytes.Length
}
foreach ($size in $sizes) {
    [byte[]]$bytes = $payloads[$size]
    $bw.Write($bytes, 0, $bytes.Length)   # explicit overload; see Get-DibBytes
}
$bw.Flush()
[System.IO.File]::WriteAllBytes($icoOut, $ico.ToArray())
$bw.Dispose(); $ico.Dispose()
Write-Host ("  -> {0} ({1} bytes, {2} sizes)" -f $icoOut, (Get-Item $icoOut).Length, $sizes.Count)

# ── webapp favicons (the webview tab/window mark) ─────────────────────────────
$icon180Bmp = New-MarkBitmap 180
$icon180Ms = New-Object System.IO.MemoryStream
$icon180Bmp.Save($icon180Ms, [System.Drawing.Imaging.ImageFormat]::Png)
$icon180Bytes = $icon180Ms.ToArray()
$icon180Ms.Dispose()
$icon180Bmp.Dispose()
[System.IO.File]::WriteAllBytes((Join-Path $webAssets 'icon-32.png'),  $pngs[32])
[System.IO.File]::WriteAllBytes((Join-Path $webAssets 'icon-180.png'), $icon180Bytes)
[System.IO.File]::WriteAllBytes((Join-Path $webAssets 'icon-256.png'), $pngs[256])
Write-Host '  -> assets/icon-32.png, icon-180.png, icon-256.png'

# ── desktop tray mark and M/D/X animation keyframes ───────────────────────────
$trayDir = Split-Path -Parent $trayOut
foreach ($gName in @('M', 'D', 'X')) {
    $lower = $gName.ToLowerInvariant()
    foreach ($sz in @(16, 32)) {
        $tb = New-TrayMarkBitmap $sz 0.50 0 2 $gName
        $outPath = Join-Path $trayDir ("tray-{0}-{1}.png" -f $lower, $sz)
        $tb.Save($outPath, [System.Drawing.Imaging.ImageFormat]::Png)
        if ($gName -eq 'M' -and $sz -eq 32) {
            $tb.Save($trayOut, [System.Drawing.Imaging.ImageFormat]::Png)
        }
        $tb.Dispose()
    }
}
Write-Host ("  -> {0} + tray-{{m,d,x}}-{{16,32}}.png" -f $trayOut)
