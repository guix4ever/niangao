package imggrid

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"strconv"

	"github.com/guix4ever/niangao/internal/protocol"
)

// PatchDiffAnalyzer performs 16x16 spatial tile luma differencing on RGBA buffers.
type PatchDiffAnalyzer struct {
	GridCols        int
	GridRows        int
	NoiseFloorLuma  int
	prevSig         []uint8
	prevW           int
	prevH           int
}

func NewPatchDiffAnalyzer() *PatchDiffAnalyzer {
	return &PatchDiffAnalyzer{
		GridCols:       16,
		GridRows:       16,
		NoiseFloorLuma: 10,
	}
}

func (p *PatchDiffAnalyzer) Reset() {
	p.prevSig = nil
}

func (p *PatchDiffAnalyzer) Analyze(img *image.RGBA) (float64, []protocol.DirtyRect) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	cols, rows := p.GridCols, p.GridRows
	if cols <= 0 {
		cols = 16
	}
	if rows <= 0 {
		rows = 16
	}
	if w < cols || h < rows {
		return 1.0, []protocol.DirtyRect{{X: 0, Y: 0, W: w, H: h}}
	}

	const samplesSide = 8
	const samplesTile = samplesSide * samplesSide
	totalTiles := cols * rows
	sig := make([]uint8, totalTiles*samplesTile)

	tileW := w / cols
	tileH := h / rows

	for ty := 0; ty < rows; ty++ {
		for tx := 0; tx < cols; tx++ {
			tIdx := ty*cols + tx
			baseOff := tIdx * samplesTile
			for sy := 0; sy < samplesSide; sy++ {
				py := ty*tileH + (sy*tileH)/samplesSide
				if py >= h {
					py = h - 1
				}
				rowOff := (b.Min.Y+py-img.Rect.Min.Y)*img.Stride - img.Rect.Min.X*4
				for sx := 0; sx < samplesSide; sx++ {
					px := tx*tileW + (sx*tileW)/samplesSide
					if px >= w {
						px = w - 1
					}
					off := rowOff + (b.Min.X+px)*4
					r := int(img.Pix[off])
					g := int(img.Pix[off+1])
					bl := int(img.Pix[off+2])
					luma := (r + (g << 1) + bl) >> 2
					if luma > 255 {
						luma = 255
					}
					sig[baseOff+sy*samplesSide+sx] = uint8(luma)
				}
			}
		}
	}

	if len(p.prevSig) != len(sig) || p.prevW != w || p.prevH != h {
		p.prevSig = sig
		p.prevW = w
		p.prevH = h
		return 1.0, []protocol.DirtyRect{{X: 0, Y: 0, W: w, H: h}}
	}

	dirtyCount := 0
	var dirty []protocol.DirtyRect
	floor := p.NoiseFloorLuma
	if floor <= 0 {
		floor = 10
	}

	for ty := 0; ty < rows; ty++ {
		for tx := 0; tx < cols; tx++ {
			tIdx := ty*cols + tx
			baseOff := tIdx * samplesTile
			diffSum := 0
			for i := 0; i < samplesTile; i++ {
				d := int(sig[baseOff+i]) - int(p.prevSig[baseOff+i])
				if d < 0 {
					d = -d
				}
				diffSum += d
			}
			if diffSum/samplesTile >= floor {
				dirtyCount++
				dirty = append(dirty, protocol.DirtyRect{
					X: tx * tileW,
					Y: ty * tileH,
					W: tileW,
					H: tileH,
				})
			}
		}
	}

	if dirtyCount > 0 {
		p.prevSig = sig
	}
	return float64(dirtyCount) / float64(totalTiles), dirty
}

// ApplyPrivacyMask redacts every pixel outside allowedLogicalRects with solid dark slate (#0B0D12)
// so non-target windows, notifications, and desktop items never leave the machine.
func ApplyPrivacyMask(img *image.RGBA, screenW, screenH int, allowedLogicalRects []protocol.LogicalRect) {
	if img == nil || screenW <= 0 || screenH <= 0 {
		return
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	scaleX := float64(w) / float64(screenW)
	scaleY := float64(h) / float64(screenH)

	var pxRects []image.Rectangle
	for _, r := range allowedLogicalRects {
		x0 := int(math.Floor(r.X * scaleX))
		y0 := int(math.Floor(r.Y * scaleY))
		x1 := int(math.Ceil((r.X + r.W) * scaleX))
		y1 := int(math.Ceil((r.Y + r.H) * scaleY))
		rect := image.Rect(b.Min.X+x0, b.Min.Y+y0, b.Min.X+x1, b.Min.Y+y1).Intersect(b)
		if !rect.Empty() {
			pxRects = append(pxRects, rect)
		}
	}

	inAllowed := func(x, y int) bool {
		for _, r := range pxRects {
			if x >= r.Min.X && x < r.Max.X && y >= r.Min.Y && y < r.Max.Y {
				return true
			}
		}
		return false
	}

	for y := b.Min.Y; y < b.Max.Y; y++ {
		rowOff := (y-img.Rect.Min.Y)*img.Stride - img.Rect.Min.X*4
		for x := b.Min.X; x < b.Max.X; x++ {
			if !inAllowed(x, y) {
				off := rowOff + x*4
				img.Pix[off] = 11
				img.Pix[off+1] = 13
				img.Pix[off+2] = 18
				img.Pix[off+3] = 255
			}
		}
	}
}

// DrawCalibrationRulerGrid overlays a [0..1000] normalized coordinate ruler grid (major=100, minor=50)
// and numeric edge labels onto an RGBA screenshot so any VLM reads exact coordinates reliably.
func DrawCalibrationRulerGrid(img *image.RGBA, cursorNormX, cursorNormY *float64) {
	if img == nil {
		return
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 64 || h < 64 {
		return
	}

	majorCol := color.RGBA{R: 0, G: 229, B: 255, A: 135}
	minorCol := color.RGBA{R: 0, G: 229, B: 255, A: 65}
	labelBg := color.RGBA{R: 12, G: 16, B: 24, A: 210}
	labelFg := color.RGBA{R: 0, G: 240, B: 255, A: 255}

	for step := 50; step < 1000; step += 50 {
		isMajor := (step%100 == 0)
		px := b.Min.X + (step*w)/1000
		py := b.Min.Y + (step*h)/1000

		for y := b.Min.Y; y < b.Max.Y; y++ {
			if !isMajor && (y%6 >= 3) {
				continue
			}
			col := minorCol
			if isMajor {
				col = majorCol
			}
			blendPixel(img, px, y, col)
		}
		for x := b.Min.X; x < b.Max.X; x++ {
			if !isMajor && (x%6 >= 3) {
				continue
			}
			col := minorCol
			if isMajor {
				col = majorCol
			}
			blendPixel(img, x, py, col)
		}

		if isMajor {
			txt := strconv.Itoa(step)
			drawBitmapLabel(img, px+3, b.Min.Y+3, txt, labelFg, labelBg)
			drawBitmapLabel(img, b.Min.X+3, py+3, txt, labelFg, labelBg)
		}
	}

	if cursorNormX != nil && cursorNormY != nil {
		cx := b.Min.X + int((*cursorNormX/1000.0)*float64(w))
		cy := b.Min.Y + int((*cursorNormY/1000.0)*float64(h))
		crossCol := color.RGBA{R: 255, G: 69, B: 58, A: 230}
		for dx := -14; dx <= 14; dx++ {
			blendPixel(img, cx+dx, cy, crossCol)
			blendPixel(img, cx+dx, cy+1, crossCol)
		}
		for dy := -14; dy <= 14; dy++ {
			blendPixel(img, cx, cy+dy, crossCol)
			blendPixel(img, cx+1, cy+dy, crossCol)
		}
	}
}

// DownscaleRGBA scales src down proportionally if max(width, height) > maxDim using box/bilinear sampling.
func DownscaleRGBA(src *image.RGBA, maxDim int) *image.RGBA {
	if src == nil || maxDim <= 0 {
		return src
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	maxSide := sw
	if sh > maxSide {
		maxSide = sh
	}
	if maxSide <= maxDim {
		return src
	}
	scale := float64(maxDim) / float64(maxSide)
	dw := int(math.Round(float64(sw) * scale))
	dh := int(math.Round(float64(sh) * scale))
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}

	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for dy := 0; dy < dh; dy++ {
		sy := b.Min.Y + (dy*sh)/dh
		sRow := (sy-src.Rect.Min.Y)*src.Stride - src.Rect.Min.X*4
		dRow := dy * dst.Stride
		for dx := 0; dx < dw; dx++ {
			sx := b.Min.X + (dx*sw)/dw
			sOff := sRow + sx*4
			dOff := dRow + dx*4
			dst.Pix[dOff] = src.Pix[sOff]
			dst.Pix[dOff+1] = src.Pix[sOff+1]
			dst.Pix[dOff+2] = src.Pix[sOff+2]
			dst.Pix[dOff+3] = 255
		}
	}
	return dst
}

func EncodeJPEG(img image.Image, quality int) ([]byte, error) {
	if quality < 15 || quality > 100 {
		quality = 72
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func blendPixel(img *image.RGBA, x, y int, c color.RGBA) {
	if !image.Pt(x, y).In(img.Bounds()) {
		return
	}
	off := img.PixOffset(x, y)
	a := uint32(c.A)
	inv := 255 - a
	img.Pix[off] = uint8((uint32(c.R)*a + uint32(img.Pix[off])*inv) / 255)
	img.Pix[off+1] = uint8((uint32(c.G)*a + uint32(img.Pix[off+1])*inv) / 255)
	img.Pix[off+2] = uint8((uint32(c.B)*a + uint32(img.Pix[off+2])*inv) / 255)
	img.Pix[off+3] = 255
}

// 5x7 crisp bitmap digit glyphs for '0'..'9'
var digit5x7 = [10][7]uint8{
	{0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E}, // 0
	{0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E}, // 1
	{0x0E, 0x11, 0x01, 0x06, 0x08, 0x10, 0x1F}, // 2
	{0x1F, 0x02, 0x04, 0x02, 0x01, 0x11, 0x0E}, // 3
	{0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02}, // 4
	{0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E}, // 5
	{0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E}, // 6
	{0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08}, // 7
	{0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E}, // 8
	{0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C}, // 9
}

func drawBitmapLabel(img *image.RGBA, x, y int, text string, fg, bg color.RGBA) {
	boxW := len(text)*6 + 3
	boxH := 9
	for py := y - 1; py < y+boxH-1; py++ {
		for px := x - 2; px < x+boxW-2; px++ {
			blendPixel(img, px, py, bg)
		}
	}
	cx := x
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch < '0' || ch > '9' {
			cx += 6
			continue
		}
		glyph := digit5x7[ch-'0']
		for row := 0; row < 7; row++ {
			bits := glyph[row]
			for col := 0; col < 5; col++ {
				if (bits>>(4-col))&1 == 1 {
					blendPixel(img, cx+col, y+row, fg)
				}
			}
		}
		cx += 6
	}
}
