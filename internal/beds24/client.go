// Package beds24 is a small client for the Beds24 API V2.
//
// It covers only what this connector uses: exchanging an invite code,
// refreshing an access token, and reading or updating properties,
// availability and bookings. It knows nothing about MCP or OAuth.
//
// The shapes below follow Beds24's published API description
// (https://api.beds24.com/v2/apiV2.yaml), checked against a live trial
// account on 28 December 2026. Where the two disagreed, the live behaviour is
// what the code follows, and a comment says so.
//
// This is an unofficial client. It is not written, reviewed or endorsed by
// Beds24.
package beds24

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the public address of API V2.
const DefaultBaseURL = "https://api.beds24.com/v2"

// maxResponseBytes caps how much of a response is read into memory. A list
// of bookings is a few hundred kilobytes at most; the cap only exists so that
// a broken or hostile reply cannot exhaust the server's memory.
const maxResponseBytes = 8 << 20 // 8 MiB

// Client talks to Beds24. Create one with New and share it: it holds no
// account state. Every call takes the token of the account it acts for.
type Client struct {
	baseURL   string
	http      *http.Client
	userAgent string
}

// New returns a client for the API at baseURL (use DefaultBaseURL outside
// tests). httpClient should have a timeout. userAgent identifies this
// connector to Beds24, which helps their support if they ever need to find
// our traffic.
func New(baseURL string, httpClient *http.Client, userAgent string) *Client {
	return &Client{
		baseURL:   strings.TrimRight(baseURL, "/"),
		http:      httpClient,
		userAgent: userAgent,
	}
}

// RateLimit is what Beds24 reported about the account's request budget.
//
// Beds24 does not count requests but "credits": each request has a cost
// (often around 1, sometimes a fraction), and an account may spend a fixed
// number of credits in every five-minute window.
type RateLimit struct {
	// Known is false when the reply carried no budget headers. The trial
	// account used during development received only the cost of each
	// request, so callers must cope with Known == false.
	Known     bool
	Limit     float64       // credits allowed per five minutes
	Remaining float64       // credits left in this window
	ResetsIn  time.Duration // time until the window starts again
	Cost      float64       // credits this request used
}

// APIError is an answer from Beds24 that says "no".
type APIError struct {
	Status     int           // HTTP status code
	Message    string        // Beds24's own explanation, if it gave one
	RetryAfter time.Duration // for rate limiting: how long to wait, if known
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("beds24: HTTP %d", e.Status)
	}
	return fmt.Sprintf("beds24: HTTP %d: %s", e.Status, e.Message)
}

// IsUnauthorized reports whether err means Beds24 does not accept the
// credential that was sent (HTTP 401): the token has expired, was deleted,
// or never existed. A new token may help.
func IsUnauthorized(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized
}

// IsForbidden reports whether err means Beds24 knows who is asking and says
// no (HTTP 403). A new token does not help. Two causes have been seen: the
// token lacks the permission for the call, and Beds24 has switched API
// access off for the whole account ("API access becomes available once the
// account has been approved"). APIError.Message carries Beds24's reason.
func IsForbidden(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden
}

// IsRateLimited reports whether err means the account's credits are used up.
func IsRateLimited(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests
}

// call describes one HTTP request to Beds24.
type call struct {
	method  string
	path    string            // for example "/bookings"
	query   url.Values        // nil for none
	headers map[string]string // the token and similar; never logged
	body    any               // encoded as JSON when not nil
}

// do sends one request and decodes a successful JSON reply into out.
//
// Tokens travel in request headers, as Beds24 requires. They are never put in
// the URL and never appear in an error, so an error from this function is
// safe to log.
func (c *Client) do(ctx context.Context, in call, out any) (RateLimit, error) {
	address := c.baseURL + in.path
	if len(in.query) > 0 {
		address += "?" + in.query.Encode()
	}

	var body io.Reader
	if in.body != nil {
		encoded, err := json.Marshal(in.body)
		if err != nil {
			return RateLimit{}, fmt.Errorf("beds24: encoding request for %s %s: %w", in.method, in.path, err)
		}
		body = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, in.method, address, body)
	if err != nil {
		return RateLimit{}, fmt.Errorf("beds24: building request for %s %s: %w", in.method, in.path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if in.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range in.headers {
		req.Header.Set(name, value)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// The error from net/http names the URL but no headers, so it holds
		// no secret. Only the path is repeated here, to keep messages short.
		return RateLimit{}, fmt.Errorf("beds24: %s %s: %w", in.method, in.path, transportError(err))
	}
	defer resp.Body.Close()

	limit := parseRateLimit(resp.Header)

	// Read one byte more than the cap, so "exactly at the cap" and "over the
	// cap" can be told apart.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return limit, fmt.Errorf("beds24: reading reply to %s %s: %w", in.method, in.path, err)
	}
	if len(raw) > maxResponseBytes {
		return limit, fmt.Errorf("beds24: reply to %s %s is larger than %d bytes", in.method, in.path, maxResponseBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return limit, newAPIError(resp, raw, limit)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return limit, fmt.Errorf("beds24: reply to %s %s is not the expected JSON: %w", in.method, in.path, err)
		}
	}
	return limit, nil
}

// transportError removes the request URL from a net/http error. The URL holds
// no secret, but it can hold a guest's name (the search text), and that has
// no business in a log line.
func transportError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// newAPIError builds an APIError from a failed reply. Beds24 explains
// failures as {"success": false, "type": "error", "code": 400, "error": "…"}.
func newAPIError(resp *http.Response, raw []byte, limit RateLimit) *APIError {
	apiErr := &APIError{Status: resp.StatusCode}

	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &body) == nil {
		apiErr.Message = strings.TrimSpace(body.Error)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		// Prefer the standard Retry-After header; fall back to Beds24's own
		// "window resets in" header.
		if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
			apiErr.RetryAfter = time.Duration(seconds) * time.Second
		} else if limit.Known {
			apiErr.RetryAfter = limit.ResetsIn
		}
	}
	return apiErr
}

// parseRateLimit reads the credit headers from a reply.
func parseRateLimit(h http.Header) RateLimit {
	var limit RateLimit

	// The API description calls the cost header "X-RequestCost"; the live
	// API sends "X-Request-Cost". Accept both.
	for _, name := range []string{"X-Request-Cost", "X-RequestCost"} {
		if cost, err := strconv.ParseFloat(h.Get(name), 64); err == nil {
			limit.Cost = cost
			break
		}
	}

	remaining, errRemaining := strconv.ParseFloat(h.Get("X-FiveMinCreditLimit-Remaining"), 64)
	if errRemaining != nil {
		return limit // budget headers are absent
	}
	limit.Known = true
	limit.Remaining = remaining
	if max, err := strconv.ParseFloat(h.Get("X-FiveMinCreditLimit"), 64); err == nil {
		limit.Limit = max
	}
	if seconds, err := strconv.ParseFloat(h.Get("X-FiveMinCreditLimit-ResetsIn"), 64); err == nil {
		limit.ResetsIn = time.Duration(seconds * float64(time.Second))
	}
	return limit
}

// tokenHeader is the header Beds24 expects an access token in.
func tokenHeader(token string) map[string]string {
	return map[string]string{"token": token}
}

// addIDs writes a list of ids the way Beds24 expects lists in a query
// string: the parameter repeated once per value (propertyId=1&propertyId=2).
func addIDs(query url.Values, name string, ids []int64) {
	for _, id := range ids {
		query.Add(name, strconv.FormatInt(id, 10))
	}
}
