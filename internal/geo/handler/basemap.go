package handler

import (
	"net/http"
	"strconv"

	"github.com/gofiber/fiber/v2"
)

// Basemap serves the offline map, one PMTiles file that browsers read in
// byte ranges. It needs no login: it is public map data, like the web app's
// own files. 404 while the file is not installed.
func Basemap(file string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if file == "" {
			return fiber.ErrNotFound
		}
		if err := c.SendFile(file); err != nil {
			return fiber.ErrNotFound // SendFile's own message shows the server's path
		}
		// The reader compares ETags to notice that the file was replaced. Taken
		// from the response, because SendFile keeps the old file open for 10 s.
		if t, err := http.ParseTime(c.GetRespHeader(fiber.HeaderLastModified)); err == nil {
			c.Set(fiber.HeaderETag, `"`+strconv.FormatInt(t.Unix(), 16)+`"`)
		}
		return nil
	}
}
