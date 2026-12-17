package refract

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

const (
	// DefaultBaseURL is Refract's public origin; the API lives under /v1.
	DefaultBaseURL = "https://getrefract.app"
	// APIResource names the API a token is for (RFC 8707). It is the same
	// value whatever origin serves the API.
	APIResource = "https://getrefract.app/v1"

	maxBodyBytes  = 8 << 20
	maxErrorBytes = 64 << 10
)

// APIError is a non-2xx answer from Refract, read from its RFC 9457 problem
// body. None of its fields carry credentials.
type APIError struct {
	Status     int
	Code       string
	Detail     string
	RequestID  string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("Refract answered %d", e.Status)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Detail != "" {
		msg += " (" + e.Detail + ")"
	}
	if e.RequestID != "" {
		msg += ", request " + e.RequestID
	}
	return msg
}

// TransportError is a request that got no HTTP answer: a refused connection,
// a timeout, a cut response.
type TransportError struct {
	Op  string
	Err error
}

func (e *TransportError) Error() string { return "Refract could not be reached: " + e.Op }
func (e *TransportError) Unwrap() error { return e.Err }

// Client calls Refract with one bearer credential.
type Client struct {
	BaseURL   string
	Token     string
	HTTP      *http.Client
	UserAgent string
	// Limiter paces requests for this credential; nil sends at once.
	Limiter *Limiter
}

// Request describes one API call.
type Request struct {
	Method  string
	Path    string
	Query   url.Values
	Body    any
	Headers map[string]string
}

// Response is a 2xx answer.
type Response struct {
	Status int
	Header http.Header
}

// Do sends req and decodes a 2xx JSON body into out (which may be nil). Any
// other status is an *APIError; a request without an answer is a
// *TransportError.
func (c *Client) Do(ctx context.Context, req Request, out any) (Response, error) {
	if c.Limiter != nil {
		if err := c.Limiter.Wait(ctx); err != nil {
			return Response{}, &TransportError{Op: "waiting for the rate limit", Err: err}
		}
	}
	target := strings.TrimRight(c.BaseURL, "/") + req.Path
	if len(req.Query) > 0 {
		target += "?" + req.Query.Encode()
	}
	var body io.Reader
	if req.Body != nil {
		encoded, err := json.Marshal(req.Body)
		if err != nil {
			return Response{}, fmt.Errorf("encode request body: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, target, body)
	if err != nil {
		return Response{}, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")
	if c.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.UserAgent != "" {
		httpReq.Header.Set("User-Agent", c.UserAgent)
	}
	if req.Body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	for key, value := range req.Headers {
		httpReq.Header.Set(key, value)
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return Response{}, &TransportError{Op: req.Method + " " + req.Path, Err: err}
	}
	defer resp.Body.Close()
	if c.Limiter != nil {
		c.Limiter.Observe(resp.Header)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return Response{}, readAPIError(resp)
	}
	result := Response{Status: resp.StatusCode, Header: resp.Header}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBytes))
		return result, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return Response{}, &TransportError{Op: "reading " + req.Path, Err: err}
	}
	if len(data) > maxBodyBytes {
		return Response{}, &TransportError{Op: "reading " + req.Path, Err: errors.New("response too large")}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return result, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return Response{}, &TransportError{Op: "decoding " + req.Path, Err: err}
	}
	return result, nil
}

func readAPIError(resp *http.Response) *APIError {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	apiErr := &APIError{Status: resp.StatusCode, RetryAfter: RetryAfter(resp.Header, time.Now())}
	var problem struct {
		Code      string `json:"code"`
		Detail    string `json:"detail"`
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(data, &problem) == nil {
		apiErr.Code = safeToken(problem.Code, 64)
		apiErr.Detail = safeToken(problem.Detail, 64)
		apiErr.RequestID = safeToken(problem.RequestID, 64)
	}
	return apiErr
}

// safeToken keeps a short machine value (a code, a detail slug, a request id)
// and drops anything that looks like prose, so an error message never repeats
// a response body.
func safeToken(value string, maxLen int) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > maxLen {
		return ""
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
		default:
			return ""
		}
	}
	return value
}

// RetryAfter reads a Retry-After header in seconds or as an HTTP date.
func RetryAfter(header http.Header, now time.Time) time.Duration {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

// IsStatus reports whether err is an *APIError with this status.
func IsStatus(err error, status int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == status
}

// AsAPIError returns err as an *APIError when it is one.
func AsAPIError(err error) (*APIError, bool) {
	var apiErr *APIError
	ok := errors.As(err, &apiErr)
	return apiErr, ok
}
