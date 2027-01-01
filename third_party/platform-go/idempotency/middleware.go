package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/alvor-technologies/iag-platform-go/apierr"
	"github.com/alvor-technologies/iag-platform-go/middleware"
)

const (
	// HeaderKey is the request header carrying the client's key.
	HeaderKey = "Idempotency-Key"
	// HeaderReplayed is set to "true" on a response served from the store.
	HeaderReplayed = "Idempotent-Replayed"

	// MaxKeyLength is the longest key accepted.
	MaxKeyLength = 255

	// DefaultMaxBodyBytes caps the request body read for hashing.
	DefaultMaxBodyBytes int64 = 16 << 20

	// AnonymousScope is the principal used when no caller is on the context.
	AnonymousScope = "anonymous"
)

// Error codes returned in the apierr envelope.
const (
	CodeKeyRequired      = "IDEMPOTENCY_KEY_REQUIRED"
	CodeKeyInvalid       = "IDEMPOTENCY_KEY_INVALID"
	CodeInProgress       = "IDEMPOTENCY_IN_PROGRESS"
	CodeKeyReused        = "IDEMPOTENCY_KEY_REUSED"
	CodeBodyTooLarge     = "IDEMPOTENCY_BODY_TOO_LARGE"
	CodeStoreUnavailable = "IDEMPOTENCY_STORE_UNAVAILABLE"
)

// Mode says what happens to a request without a key.
type Mode int

const (
	// Optional passes requests without a key straight to the handler.
	Optional Mode = iota
	// Required rejects requests without a key with 400. Use it on money routes.
	Required
)

// Options configures the middleware.
type Options struct {
	Mode Mode

	// MaxBodyBytes caps the request body; a larger body gets 413. Zero means
	// DefaultMaxBodyBytes.
	MaxBodyBytes int64

	// StaleAfter lets a retry take over a key that has been in_progress for
	// longer than this, on the assumption that the process running it died.
	// Zero (the default) never takes over: such a key answers 409 until
	// Prune removes it. Set it well above the route's longest run time,
	// because a takeover of a request that is still running would run the
	// handler twice.
	StaleAfter time.Duration

	// SuccessOnly stores only 2xx answers and releases the key on any other.
	// Set it when a refused write can succeed later unchanged, such as an
	// offline edit that arrives before the record it edits: a stored 404 would
	// otherwise be replayed for as long as the key is kept.
	SuccessOnly bool

	// Logger receives store failures that happen after the handler ran.
	// Nil means slog.Default().
	Logger *slog.Logger
}

// Middleware returns gin middleware that makes the route idempotent. Register
// it per route, after middleware.Principal.
//
// For a request with a key, the key is claimed (inserted as in_progress)
// before the handler runs, so two concurrent requests with one key can never
// both run it. Then:
//   - a retry of a completed request with the same body replays the stored
//     status, body and the Location and ETag headers, with
//     Idempotent-Replayed: true;
//   - a retry while the first is still running gets 409 IDEMPOTENCY_IN_PROGRESS;
//   - the same key with a different request gets 422 IDEMPOTENCY_KEY_REUSED;
//   - a 5xx response, a panic, or a 408/425/429 response is not stored: the key
//     is released so that the caller can retry. With Options.SuccessOnly the
//     same goes for every answer outside 2xx.
func Middleware(store *Store, opts Options) gin.HandlerFunc {
	if store == nil {
		panic("idempotency: Middleware requires a non-nil store")
	}
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return func(c *gin.Context) {
		key := c.GetHeader(HeaderKey)
		if key == "" {
			if opts.Mode == Required {
				apierr.Write(c, http.StatusBadRequest, CodeKeyRequired,
					"this request needs an Idempotency-Key header")
				return
			}
			c.Next()
			return
		}
		if !validKey(key) {
			apierr.Write(c, http.StatusBadRequest, CodeKeyInvalid,
				fmt.Sprintf("Idempotency-Key must be 1 to %d printable characters", MaxKeyLength))
			return
		}

		body, tooLarge, err := readBody(c.Request, maxBody)
		if tooLarge {
			apierr.Write(c, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body too large")
			return
		}
		if err != nil {
			apierr.BadRequest(c, "could not read request body")
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(body))

		scope := Scope(c)
		hash := requestHash(c.Request, body)
		ctx := c.Request.Context()

		owned, rec, err := store.acquire(ctx, scope, key, hash, opts.StaleAfter)
		if err != nil {
			logger.ErrorContext(ctx, "idempotency: claim key failed", "scope", scope, "err", err)
			apierr.Write(c, http.StatusServiceUnavailable, CodeStoreUnavailable,
				"could not check the Idempotency-Key; try again")
			return
		}
		if !owned {
			switch {
			case rec.requestHash != hash:
				apierr.Write(c, http.StatusUnprocessableEntity, CodeKeyReused,
					"this Idempotency-Key was already used for a different request")
			case rec.status == statusCompleted:
				for name, value := range rec.headers {
					c.Header(name, value)
				}
				c.Header(HeaderReplayed, "true")
				c.Data(rec.responseCode, rec.contentType, rec.responseBody)
				c.Abort()
			default:
				apierr.Write(c, http.StatusConflict, CodeInProgress,
					"a request with this Idempotency-Key is still running; retry later")
			}
			return
		}

		rw := &capturingWriter{ResponseWriter: c.Writer}
		c.Writer = rw

		// The request context may already be cancelled when the handler
		// returns, so the follow-up writes use their own short deadline.
		after := func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		}

		panicked := true
		defer func() {
			if !panicked {
				return
			}
			actx, cancel := after()
			defer cancel()
			if err := store.release(actx, scope, key); err != nil {
				logger.ErrorContext(ctx, "idempotency: release key after panic failed", "scope", scope, "err", err)
			}
		}()
		c.Next()
		panicked = false

		status := rw.Status()
		actx, cancel := after()
		defer cancel()
		if !storable(status) || (opts.SuccessOnly && (status < 200 || status > 299)) {
			if err := store.release(actx, scope, key); err != nil {
				logger.ErrorContext(ctx, "idempotency: release key failed", "scope", scope, "status", status, "err", err)
			}
			return
		}
		// If this fails the key stays in_progress: retries get 409 rather
		// than running the handler a second time.
		if err := store.complete(actx, scope, key, status, rw.buf.Bytes(),
			rw.Header().Get("Content-Type"), replayHeaders(rw.Header())); err != nil {
			logger.ErrorContext(ctx, "idempotency: store response failed", "scope", scope, "status", status, "err", err)
		}
	}
}

// replayedHeaders are the response headers, besides Content-Type, that are
// stored with a response and sent again on replay.
var replayedHeaders = []string{"Location", "ETag"}

// replayHeaders picks the allowlisted headers the handler set.
func replayHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for _, name := range replayedHeaders {
		if v := h.Get(name); v != "" {
			out[name] = v
		}
	}
	return out
}

// Scope returns the scope a key is stored under: the caller's principal id
// (user uuid or client:<id>), the method and the route template.
func Scope(c *gin.Context) string {
	principal := middleware.PrincipalIDFrom(c)
	if principal == "" {
		principal = AnonymousScope
	}
	route := c.FullPath()
	if route == "" {
		route = c.Request.URL.Path
	}
	return principal + " " + c.Request.Method + " " + route
}

// validKey accepts 1 to MaxKeyLength printable ASCII characters.
func validKey(key string) bool {
	if len(key) == 0 || len(key) > MaxKeyLength {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

// storable reports whether a response is final. 5xx, and the 4xx codes that
// mean "try again later", leave the key free for a retry.
func storable(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return status < 500
}

func readBody(r *http.Request, max int64) ([]byte, bool, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return []byte{}, false, nil
	}
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if int64(len(body)) > max {
		return nil, true, nil
	}
	return body, false, nil
}

// requestHash is SHA-256 over the request path, query and body. The path is
// included because the scope holds the route template, not the concrete
// path: the same key sent to /orders/1/approve and /orders/2/approve must
// not replay the first answer for the second order.
func requestHash(r *http.Request, body []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s\n%d:%s\n", len(r.URL.Path), r.URL.Path, len(r.URL.RawQuery), r.URL.RawQuery)
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// capturingWriter copies the response body as the handler writes it.
type capturingWriter struct {
	gin.ResponseWriter
	buf bytes.Buffer
}

func (w *capturingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.buf.Write(b[:n])
	return n, err
}

func (w *capturingWriter) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	w.buf.WriteString(s[:n])
	return n, err
}
