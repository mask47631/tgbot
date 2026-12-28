package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"math"
	randv2 "math/rand/v2"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const (
	captchaAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	captchaLength   = 4
	captchaWidth    = 360
	captchaHeight   = 140
)

var (
	captchaFontOnce sync.Once
	captchaFont     *opentype.Font
	captchaFontErr  error
)

func loadCaptchaFont() (*opentype.Font, error) {
	captchaFontOnce.Do(func() {
		captchaFont, captchaFontErr = opentype.Parse(gobold.TTF)
	})
	return captchaFont, captchaFontErr
}

func captchaFace(size float64) (font.Face, error) {
	f, err := loadCaptchaFont()
	if err != nil {
		return nil, err
	}
	return opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
}

func randomToken(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func generateCaptchaCode() string {
	b := make([]byte, captchaLength)
	for i := range b {
		b[i] = captchaAlphabet[randv2.IntN(len(captchaAlphabet))]
	}
	return string(b)
}

// generateCaptchaChallenge returns the correct answer and four shuffled
// options (the answer plus three random distractors).
func generateCaptchaChallenge() (answer string, options []string) {
	answer = generateCaptchaCode()
	options = make([]string, 0, 4)
	options = append(options, answer)
	for len(options) < 4 {
		c := generateCaptchaCode()
		dup := false
		for _, o := range options {
			if o == c {
				dup = true
				break
			}
		}
		if !dup {
			options = append(options, c)
		}
	}
	randv2.Shuffle(len(options), func(i, j int) {
		options[i], options[j] = options[j], options[i]
	})
	return answer, options
}

func randomPastelColor() color.NRGBA {
	return color.NRGBA{
		R: uint8(175 + randv2.IntN(70)),
		G: uint8(175 + randv2.IntN(70)),
		B: uint8(175 + randv2.IntN(70)),
		A: 255,
	}
}

func randomTextColor() color.NRGBA {
	return color.NRGBA{
		R: uint8(10 + randv2.IntN(120)),
		G: uint8(10 + randv2.IntN(120)),
		B: uint8(10 + randv2.IntN(140)),
		A: 255,
	}
}

func randomLineColor() color.NRGBA {
	return color.NRGBA{
		R: uint8(60 + randv2.IntN(140)),
		G: uint8(60 + randv2.IntN(140)),
		B: uint8(60 + randv2.IntN(140)),
		A: 255,
	}
}

func lerpColor(a, b color.NRGBA, t float64) color.NRGBA {
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	return color.NRGBA{
		R: uint8(float64(a.R)*(1-t) + float64(b.R)*t),
		G: uint8(float64(a.G)*(1-t) + float64(b.G)*t),
		B: uint8(float64(a.B)*(1-t) + float64(b.B)*t),
		A: 255,
	}
}

func blendPixel(img *image.NRGBA, x, y int, c color.NRGBA, a float64) {
	if x < 0 || y < 0 || x >= img.Rect.Dx() || y >= img.Rect.Dy() || a <= 0 {
		return
	}
	if a > 1 {
		a = 1
	}
	idx := img.PixOffset(x, y)
	ia := uint32(a*255 + 0.5)
	inv := 255 - ia
	img.Pix[idx+0] = uint8((uint32(c.R)*ia + uint32(img.Pix[idx+0])*inv) / 255)
	img.Pix[idx+1] = uint8((uint32(c.G)*ia + uint32(img.Pix[idx+1])*inv) / 255)
	img.Pix[idx+2] = uint8((uint32(c.B)*ia + uint32(img.Pix[idx+2])*inv) / 255)
	img.Pix[idx+3] = 255
}

func drawBezier(img *image.NRGBA, x0, y0, cx, cy, x1, y1 float64, col color.NRGBA, alpha float64, thickness int) {
	steps := int(math.Hypot(x1-x0, y1-y0)*2) + 24
	for i := 0; i <= steps; i++ {
		t := float64(i) / float64(steps)
		mt := 1 - t
		x := mt*mt*x0 + 2*mt*t*cx + t*t*x1
		y := mt*mt*y0 + 2*mt*t*cy + t*t*y1
		ix, iy := int(math.Round(x)), int(math.Round(y))
		for dx := -thickness; dx <= thickness; dx++ {
			for dy := -thickness; dy <= thickness; dy++ {
				if dx*dx+dy*dy <= thickness*thickness {
					blendPixel(img, ix+dx, iy+dy, col, alpha)
				}
			}
		}
	}
}

type glyphBitmap struct {
	img *image.NRGBA
	w   int
	h   int
}

func renderGlyph(face font.Face, r rune) *glyphBitmap {
	adv := font.MeasureString(face, string(r)).Ceil()
	metrics := face.Metrics()
	ascent := metrics.Ascent.Ceil()
	descent := metrics.Descent.Ceil()
	pad := 8
	w := adv + pad*2
	h := ascent + descent + pad*2
	if w < 12 {
		w = 12
	}
	if h < 12 {
		h = 12
	}
	tex := image.NewNRGBA(image.Rect(0, 0, w, h))
	d := &font.Drawer{
		Dst:  tex,
		Src:  image.NewUniform(color.Black),
		Face: face,
		Dot:  fixed.P(pad, ascent+pad),
	}
	d.DrawString(string(r))
	return &glyphBitmap{img: tex, w: w, h: h}
}

func sampleAlphaBilinear(img *image.NRGBA, x, y float64) float64 {
	if x < 0 || y < 0 || x > float64(img.Rect.Dx()-1) || y > float64(img.Rect.Dy()-1) {
		return 0
	}
	x0, y0 := int(math.Floor(x)), int(math.Floor(y))
	x1, y1 := x0+1, y0+1
	if x1 >= img.Rect.Dx() {
		x1 = img.Rect.Dx() - 1
	}
	if y1 >= img.Rect.Dy() {
		y1 = img.Rect.Dy() - 1
	}
	fx, fy := x-float64(x0), y-float64(y0)
	a00 := float64(img.Pix[img.PixOffset(x0, y0)+3]) / 255
	a10 := float64(img.Pix[img.PixOffset(x1, y0)+3]) / 255
	a01 := float64(img.Pix[img.PixOffset(x0, y1)+3]) / 255
	a11 := float64(img.Pix[img.PixOffset(x1, y1)+3]) / 255
	top := a00*(1-fx) + a10*fx
	bottom := a01*(1-fx) + a11*fx
	return top*(1-fy) + bottom*fy
}

func compositeGlyph(dst *image.NRGBA, g *glyphBitmap, centerX, centerY, angle float64, col color.NRGBA, alpha float64) {
	cosA, sinA := math.Cos(angle), math.Sin(angle)
	hw, hh := float64(g.w)/2, float64(g.h)/2
	radius := math.Hypot(hw, hh)
	minX := int(math.Floor(centerX - radius))
	maxX := int(math.Ceil(centerX + radius))
	minY := int(math.Floor(centerY - radius))
	maxY := int(math.Ceil(centerY + radius))
	for y := minY; y <= maxY; y++ {
		if y < 0 || y >= dst.Rect.Dy() {
			continue
		}
		for x := minX; x <= maxX; x++ {
			if x < 0 || x >= dst.Rect.Dx() {
				continue
			}
			dx := float64(x) - centerX
			dy := float64(y) - centerY
			sx := dx*cosA + dy*sinA + hw - 0.5
			sy := -dx*sinA + dy*cosA + hh - 0.5
			cov := sampleAlphaBilinear(g.img, sx, sy)
			if cov > 0 {
				blendPixel(dst, x, y, col, cov*alpha)
			}
		}
	}
}

func renderCaptcha(code string) ([]byte, error) {
	img := image.NewNRGBA(image.Rect(0, 0, captchaWidth, captchaHeight))

	c1 := randomPastelColor()
	c2 := randomPastelColor()
	for y := 0; y < captchaHeight; y++ {
		ty := float64(y) / float64(captchaHeight-1)
		for x := 0; x < captchaWidth; x++ {
			tx := float64(x) / float64(captchaWidth-1)
			t := (tx + ty) / 2
			img.SetNRGBA(x, y, lerpColor(c1, c2, t))
		}
	}

	// Background noise dots.
	for i := 0; i < 380; i++ {
		x := randv2.IntN(captchaWidth)
		y := randv2.IntN(captchaHeight)
		blendPixel(img, x, y, randomLineColor(), 0.12+randv2.Float64()*0.25)
	}

	// Background interference curves.
	for i := 0; i < 5; i++ {
		col := randomLineColor()
		alpha := 0.22 + randv2.Float64()*0.18
		x0 := randv2.Float64() * 60
		y0 := randv2.Float64() * float64(captchaHeight)
		x1 := float64(captchaWidth) - randv2.Float64()*60
		y1 := randv2.Float64() * float64(captchaHeight)
		cx := float64(captchaWidth) * (0.25 + randv2.Float64()*0.5)
		cy := randv2.Float64() * float64(captchaHeight)
		drawBezier(img, x0, y0, cx, cy, x1, y1, col, alpha, 1)
	}

	// Characters.
	margin := 30.0
	cell := (float64(captchaWidth) - 2*margin) / float64(len(code))
	for i, r := range code {
		size := 64 + randv2.Float64()*14
		face, err := captchaFace(size)
		if err != nil {
			return nil, err
		}
		g := renderGlyph(face, r)
		_ = face.Close()
		centerX := margin + cell*(float64(i)+0.5) + (randv2.Float64()-0.5)*12
		centerY := float64(captchaHeight)/2 + (randv2.Float64()-0.5)*18
		angle := (randv2.Float64() - 0.5) * 0.75
		col := randomTextColor()
		alpha := 0.88 + randv2.Float64()*0.12
		// Subtle shadow improves contrast without hurting readability.
		shadow := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
		compositeGlyph(img, g, centerX+2, centerY+2, angle, shadow, 0.35)
		compositeGlyph(img, g, centerX, centerY, angle, col, alpha)
	}

	// Foreground interference curves crossing the text.
	for i := 0; i < 2; i++ {
		col := randomLineColor()
		x0 := randv2.Float64() * 80
		x1 := float64(captchaWidth) - randv2.Float64()*80
		y0 := 20 + randv2.Float64()*float64(captchaHeight-40)
		y1 := 20 + randv2.Float64()*float64(captchaHeight-40)
		cx := float64(captchaWidth) * (0.3 + randv2.Float64()*0.4)
		cy := float64(captchaHeight) * (0.15 + randv2.Float64()*0.7)
		drawBezier(img, x0, y0, cx, cy, x1, y1, col, 0.38, 1)
	}

	// A few final speckles.
	for i := 0; i < 90; i++ {
		x := randv2.IntN(captchaWidth)
		y := randv2.IntN(captchaHeight)
		blendPixel(img, x, y, randomTextColor(), 0.18+randv2.Float64()*0.2)
	}

	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
