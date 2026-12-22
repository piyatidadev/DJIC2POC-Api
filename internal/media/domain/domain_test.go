package domain

import "testing"

func TestLensFromName(t *testing.T) {
	cases := map[string]Lens{
		"DJI_20260310101530_0004_W.JPG":           LensWide,
		"DJI_20260310101530_0005_Z.JPG":           LensZoom,
		"dji_20260310101530_0006_t.jpg":           LensIR,
		"DJI_20260310101530_0007_V.JPG":           LensVisible,
		"DJI_20260310101530_0008_S.JPG":           LensSR,
		"DJI_20220831151616_0004_W_Waypoint4.JPG": LensWide,
		"DJI_20260310101530_0009_T.MP4":           LensIR,
		"DJI_20260310101530_0010_D.JPG":           "",
		"DJI_0001.JPG":                            "",
		"photo.jpg":                               "",
		"DJI_20260310101530_0004_WIDE.JPG":        "",
	}
	for name, want := range cases {
		if got := LensFromName(name); got != want {
			t.Errorf("LensFromName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestKindFromName(t *testing.T) {
	if KindFromName("a.MP4") != KindVideo || KindFromName("a.mov") != KindVideo || KindFromName("a.JPG") != KindPhoto {
		t.Fatal("kind")
	}
}

func TestBBoxValid(t *testing.T) {
	if !(BBox{100, 13, 101, 14}).Valid() || (BBox{101, 13, 100, 14}).Valid() || (BBox{-181, 0, 0, 1}).Valid() {
		t.Fatal("bbox")
	}
}
