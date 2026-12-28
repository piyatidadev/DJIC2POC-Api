package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

func TestBasemap(t *testing.T) {
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	app.Get("/map", Basemap("testdata/base map.pmtiles"))
	app.Get("/missing", Basemap("testdata/none.pmtiles"))
	app.Get("/unset", Basemap(""))

	get := func(path, rng string) (*http.Response, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res, string(b)
	}

	res, body := get("/map", "bytes=8-11")
	if res.StatusCode != http.StatusPartialContent || body != "0123" {
		t.Fatalf("range: %d %q", res.StatusCode, body)
	}
	if got := res.Header.Get("Content-Range"); got != "bytes 8-11/18" {
		t.Errorf("Content-Range %q", got)
	}
	if res.Header.Get("ETag") == "" {
		t.Error("no ETag")
	}
	// The first read asks for 16 KiB, more than a small file has.
	if res, body = get("/map", "bytes=0-16383"); res.StatusCode != http.StatusPartialContent || len(body) != 18 {
		t.Errorf("range past the end: %d, %d bytes", res.StatusCode, len(body))
	}
	for _, path := range []string{"/missing", "/unset"} {
		if res, body = get(path, "bytes=0-3"); res.StatusCode != http.StatusNotFound || strings.Contains(body, "testdata") {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
}
