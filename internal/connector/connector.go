// Package connector defines how tally reads open work from a source. Every
// connector is read-only: it lists items and never writes back.
package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

// Prev is what the store knew about an item after the last sync. Connectors
// use it to skip expensive per-item calls when nothing changed.
type Prev struct {
	Updated   time.Time
	LastHuman time.Time
}

// ErrDisabled means the source is configured but can't run (e.g. its
// optional token is absent). The store leaves its items untouched.
var ErrDisabled = errors.New("source disabled")

// Auth returns the value of the auth header. The client asks for it on every
// request, so a login that was renewed (a rotated token file, an hour-long
// GitHub App token) is used without a restart.
type Auth func(context.Context) (string, error)

// Client is a small JSON HTTP client with bearer auth and pagination.
type Client struct {
	HTTP      *http.Client
	Base      string // API base URL, no trailing slash
	AuthHdr   string // header name, e.g. "PRIVATE-TOKEN" or "Authorization"
	Auth      Auth
	UserAgent string
	Tracer    string
}

// NewClient returns a client with a sane timeout. auth may be nil.
func NewClient(base, hdr string, auth Auth) *Client {
	return &Client{HTTP: &http.Client{Timeout: 30 * time.Second}, Base: strings.TrimRight(base, "/"), AuthHdr: hdr, Auth: auth, UserAgent: "tally"}
}

var linkNext = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// Get fetches one URL (absolute or relative to Base) into out and returns
// the next-page URL ("" when done). Pagination follows the Link header
// (GitHub and GitLab both send it).
func (c *Client) Get(ctx context.Context, u string, out any) (string, error) {
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = c.Base + u
	}
	ctx, span := otel.Tracer("github.com/jfryman/tally").Start(ctx, "http.get")
	defer span.End()
	pu, _ := url.Parse(u)
	if pu != nil {
		span.SetAttributes(attribute.String("url.path", pu.Path))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	if c.Auth != nil {
		v, err := c.Auth(ctx)
		if err != nil {
			return "", err
		}
		req.Header.Set(c.AuthHdr, v)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", &HTTPError{Status: resp.StatusCode, Path: pathOf(u), Body: strings.TrimSpace(string(b))}
	}
	if s, ok := out.(*[]byte); ok {
		*s, err = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		return "", err
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return "", fmt.Errorf("%s: decode: %w", pathOf(u), err)
	}
	if m := linkNext.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
		return m[1], nil
	}
	return "", nil
}

// GetAll follows pagination, appending every page into *out (a slice).
func GetAll[T any](ctx context.Context, c *Client, u string, max int) ([]T, error) {
	var all []T
	for u != "" {
		var page []T
		next, err := c.Get(ctx, u, &page)
		if err != nil {
			return all, err
		}
		all = append(all, page...)
		if max > 0 && len(all) >= max {
			break
		}
		u = next
	}
	return all, nil
}

// HTTPError is a non-200 response. Token values never appear in it.
type HTTPError struct {
	Status int
	Path   string
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("%s: HTTP %d %s", e.Path, e.Status, e.Body) }

// IsNotFound reports a 404.
func IsNotFound(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == http.StatusNotFound
}

func pathOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return "?"
	}
	return p.Path
}

// ParallelMap runs f over in with n workers and keeps order.
func ParallelMap[I, O any](ctx context.Context, n int, in []I, f func(context.Context, I) (O, error)) ([]O, error) {
	out := make([]O, len(in))
	errs := make([]error, len(in))
	ch := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < n; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				out[i], errs[i] = f(ctx, in[i])
			}
		}()
	}
	for i := range in {
		if ctx.Err() != nil {
			break
		}
		ch <- i
	}
	close(ch)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return out, errors.Join(errs...)
}

// PartialFetchError says returned items can be upserted, but absent items
// cannot be treated as gone because the source snapshot is incomplete.
type PartialFetchError struct{ Err error }

func (e *PartialFetchError) Error() string { return e.Err.Error() }
func (e *PartialFetchError) Unwrap() error { return e.Err }
