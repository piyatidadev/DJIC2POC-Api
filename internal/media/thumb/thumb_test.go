package thumb

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func jpg(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		img.Set(x, x%h, color.RGBA{255, 0, 0, 255})
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestMakeScalesLongSide(t *testing.T) {
	for _, c := range []struct{ w, h, ww, wh int }{
		{4000, 3000, 512, 384},
		{3000, 4000, 384, 512},
		{300, 200, 300, 200},
	} {
		out, err := Make(bytes.NewReader(jpg(t, c.w, c.h)), 512)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Width != c.ww || cfg.Height != c.wh {
			t.Errorf("%dx%d → %dx%d, want %dx%d", c.w, c.h, cfg.Width, cfg.Height, c.ww, c.wh)
		}
	}
}

func TestMakeRejectsGarbage(t *testing.T) {
	if _, err := Make(bytes.NewReader([]byte("not an image")), 512); err == nil {
		t.Fatal("want error")
	}
}
