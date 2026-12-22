// Package httpx holds the Fiber error handler and JSON error shape shared by
// every module: {"error":{"code":"...","message":"..."}}.
package httpx

import (
	"errors"
	"strconv"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func status(k apperr.Kind) int {
	switch k {
	case apperr.Invalid:
		return fiber.StatusBadRequest
	case apperr.Unauthorized:
		return fiber.StatusUnauthorized
	case apperr.Forbidden:
		return fiber.StatusForbidden
	case apperr.NotFound:
		return fiber.StatusNotFound
	case apperr.Conflict:
		return fiber.StatusConflict
	case apperr.TooMany:
		return fiber.StatusTooManyRequests
	case apperr.Unavailable:
		return fiber.StatusServiceUnavailable
	default:
		return fiber.StatusInternalServerError
	}
}

// ErrorHandler turns any returned error into the shared JSON shape. Unknown
// errors are logged and reported as a generic 500 so internals never leak.
func ErrorHandler(log zerolog.Logger) fiber.ErrorHandler {
	return func(c *fiber.Ctx, err error) error {
		var b errorBody
		code := fiber.StatusInternalServerError

		var fe *fiber.Error
		if ae, ok := apperr.As(err); ok {
			code = status(ae.Kind)
			b.Error.Code, b.Error.Message = ae.Code, ae.Msg
			if ae.RetryAfter > 0 {
				c.Set(fiber.HeaderRetryAfter, strconv.Itoa(int(ae.RetryAfter.Seconds()+0.999)))
			}
			if ae.Kind == apperr.Internal {
				log.Error().Err(err).Str("path", c.Path()).Msg("internal error")
			}
		} else if errors.As(err, &fe) {
			code = fe.Code
			b.Error.Code, b.Error.Message = "http_"+strconv.Itoa(fe.Code), fe.Message
		} else {
			log.Error().Err(err).Str("method", c.Method()).Str("path", c.Path()).Msg("unhandled error")
			b.Error.Code, b.Error.Message = "internal", "internal server error"
		}
		return c.Status(code).JSON(b)
	}
}
