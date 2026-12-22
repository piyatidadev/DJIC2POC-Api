// Package thumb makes the 512 px JPEG thumbnails of the photos page.
package thumb

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // some payloads save PNG
	"io"

	"golang.org/x/image/draw"
)

// MaxPixels refuses images whose header claims more than this, before
// decoding (a 48 MP Matrice 4 wide photo is 8064×6048 ≈ 49 MP).
const MaxPixels = 120_000_000

// Make decodes r and returns a JPEG whose longer side is at most maxSide.
// Smaller images keep their size.
func Make(r io.Reader, maxSide int) ([]byte, error) {
	var buf bytes.Buffer
	tee := io.TeeReader(r, &buf)
	cfg, _, err := image.DecodeConfig(tee)
	if err != nil {
		return nil, fmt.Errorf("thumb: read header: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return nil, errors.New("thumb: image too large or empty")
	}
	src, _, err := image.Decode(io.MultiReader(&buf, r))
	if err != nil {
		return nil, fmt.Errorf("thumb: decode: %w", err)
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > maxSide || h > maxSide {
		if w >= h {
			h = max(1, h*maxSide/w)
			w = maxSide
		} else {
			w = max(1, w*maxSide/h)
			h = maxSide
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	// ApproxBiLinear is ~10× faster than CatmullRom on 48 MP sources and
	// looks the same at thumbnail size.
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
