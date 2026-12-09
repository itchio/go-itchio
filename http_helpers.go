package itchio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/getlantern/idletiming"
	"github.com/itchio/httpkit/redirect"
	"github.com/mitchellh/mapstructure"
	pkgerrors "github.com/pkg/errors"
)

func getDebugLevel() int64 {
	val, err := strconv.ParseInt(os.Getenv("GO_ITCHIO_DEBUG"), 10, 64)
	if err != nil {
		return 0
	}
	return val
}

var (
	debugLevel   = getDebugLevel()
	logRequests  = debugLevel >= 1
	dumpAPICalls = debugLevel >= 2
)

var sensitiveLogQueryKeys = map[string]struct{}{
	"api_key":       {},
	"password":      {},
	"secret":        {},
	"refresh_token": {},
	"code":          {},
	"code_verifier": {},
	"device_code":   {},
	"token":         {},
}

// isRetriableError checks if an error is a transient network error that should be retried
func isRetriableError(err error) bool {
	// Server closed idle connection before client did
	if errors.Is(err, idletiming.ErrIdled) {
		return true
	}

	// TLS handshake timeout (no exported error type)
	if strings.Contains(err.Error(), "TLS handshake timeout") {
		return true
	}

	return false
}

func sanitizeURLForLog(u *url.URL) string {
	if u == nil {
		return ""
	}

	sanitized := *u
	values := sanitized.Query()
	for key, vv := range values {
		if _, ok := sensitiveLogQueryKeys[strings.ToLower(key)]; !ok {
			continue
		}
		for i := range vv {
			vv[i] = "REDACTED"
		}
		values[key] = vv
	}
	sanitized.RawQuery = values.Encode()
	return sanitized.String()
}

func (c *Client) logHTTPAttempt(ctx context.Context, req *http.Request, res *http.Response, err error, duration time.Duration, attempt int, retrying bool, retryReason string) {
	if c.Logger == nil || req == nil {
		return
	}

	statusCode := 0
	if res != nil {
		statusCode = res.StatusCode
	}

	args := []any{
		"method", req.Method,
		"url", sanitizeURLForLog(req.URL),
		"status_code", statusCode,
		"duration_ms", duration.Milliseconds(),
		"attempt", attempt,
		"retrying", retrying,
	}
	if retryReason != "" {
		args = append(args, "retry_reason", retryReason)
	}
	if err != nil {
		args = append(args, "error", err.Error())
	}

	c.Logger.DebugContext(ctx, "http request", args...)
}

// Get performs an HTTP GET request to the API
func (c *Client) Get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	return c.Do(req)
}

// GetResponse performs an HTTP GET request and parses the API response.
func (c *Client) GetResponse(ctx context.Context, url string, dst any) error {
	resp, err := c.Get(ctx, url)
	if err != nil {
		return pkgerrors.WithStack(err)
	}

	err = ParseAPIResponse(dst, resp)
	if err != nil {
		return pkgerrors.WithStack(err)
	}

	return nil
}

// PostForm performs an HTTP POST request to the API, with url-encoded parameters
func (c *Client) PostForm(ctx context.Context, url string, data url.Values) (*http.Response, error) {
	encoded := data.Encode()
	req, err := http.NewRequest("POST", url, strings.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Set GetBody so the request can be retried on 401 (OAuth token refresh)
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(encoded)), nil
	}
	return c.Do(req)
}

// PostFormResponse performs an HTTP POST request to the API *and* parses the API response.
func (c *Client) PostFormResponse(ctx context.Context, url string, data url.Values, dst any) error {
	resp, err := c.PostForm(ctx, url, data)
	if err != nil {
		return pkgerrors.WithStack(err)
	}

	err = ParseAPIResponse(dst, resp)
	if err != nil {
		return pkgerrors.WithStack(err)
	}

	return nil
}

// Do performs a request (any method) to the API server. It takes care of
// JWT or API key authentication, sets the proper user agent, and has
// built-in retry. It refuses, with an error, a request for any scheme or
// host other than BaseURL's, and never forwards credentials or Referer on a
// redirect. Use a plain http.Client for anything that isn't the API.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	return c.doWithRetry(req, true)
}

// doWithRetry performs the request with optional 401 retry for OAuth clients
func (c *Client) doWithRetry(req *http.Request, allow401Retry bool) (*http.Response, error) {
	return c.doWithRetryWithAttempt(req, allow401Retry, 0)
}

// doWithRetryWithAttempt performs the request with optional 401 retry for OAuth clients,
// tracking an offset for nested retry flows (OAuth 401 refresh retry).
func (c *Client) doWithRetryWithAttempt(req *http.Request, allow401Retry bool, attemptOffset int) (*http.Response, error) {
	ctx := req.Context()

	// Skip OAuth machinery for token refresh requests (prevents deadlock)
	skipOAuth := shouldSkipOAuthRefresh(ctx)

	if err := c.authorizeRequest(req); err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	req.Header.Set("Accept-Language", c.AcceptedLanguage)
	req.Header.Set("Accept", "application/vnd.itch.v2")

	var res *http.Response
	var err error

	if logRequests {
		fmt.Fprintf(os.Stderr, "%s %s [request]\n", req.Method, req.URL)
	}

	if dumpAPICalls {
		for k, vv := range req.Header {
			for _, v := range vv {
				fmt.Fprintf(os.Stderr, "[request] %s: %s\n", k, v)
			}
		}
	}

	// redirects never carry credentials or Referer, see package redirect
	httpClient := redirect.Client(c.HTTPClient)

	retryPatterns := append(c.RetryPatterns, time.Millisecond)
	attempt := attemptOffset

	for i, sleepTime := range retryPatterns {
		lastAttempt := i == len(retryPatterns)-1
		attempt++

		r := c.Limiter.Reserve()
		if !r.OK() {
			return nil, pkgerrors.Errorf("invalid rate limiter settings")
		}
		limitDelay := r.Delay()
		time.Sleep(limitDelay)

		if c.onOutgoingRequest != nil {
			c.onOutgoingRequest(req)
		}

		attemptStart := time.Now()
		res, err = httpClient.Do(req)
		attemptDuration := time.Since(attemptStart)

		if err != nil {
			if isRetriableError(err) && !lastAttempt {
				c.logHTTPAttempt(ctx, req, nil, err, attemptDuration, attempt, true, "transient_error")
				time.Sleep(sleepTime + time.Duration(rand.Int()%1000)*time.Millisecond)
				continue
			}

			c.logHTTPAttempt(ctx, req, nil, err, attemptDuration, attempt, false, "")
			return nil, err
		}

		if res.StatusCode == 503 {
			if lastAttempt {
				// out of retries: hand the response back, body intact,
				// without sleeping first
				c.logHTTPAttempt(ctx, req, res, nil, attemptDuration, attempt, false, "")
				if c.onRateLimited != nil {
					c.onRateLimited(req, res)
				}
				return res, nil
			}
			c.logHTTPAttempt(ctx, req, res, nil, attemptDuration, attempt, true, "rate_limited_503")
			res.Body.Close()

			// Rate limited, try again according to patterns.
			// following https://cloud.google.com/storage/docs/json_api/v1/how-tos/upload#exp-backoff to the letter
			actualSleepTime := sleepTime + time.Duration(rand.Int()%1000)*time.Millisecond
			if c.onRateLimited != nil {
				c.onRateLimited(req, res)
			}
			if logRequests {
				fmt.Fprintf(os.Stderr, "%s %s [rate limited, sleeping %v]\n", req.Method, req.URL, actualSleepTime)
			}
			time.Sleep(actualSleepTime)
			continue
		}

		// Handle 401 for OAuth clients - attempt one token refresh and retry.
		// Only a 401 from the API server itself counts: after a redirect,
		// res comes from wherever the redirect pointed.
		fromAPI := res.Request != nil && c.checkAPIRequest(res.Request) == nil
		if res.StatusCode == 401 && fromAPI && c.isOAuthClient() && allow401Retry && !skipOAuth {
			c.logHTTPAttempt(ctx, req, res, nil, attemptDuration, attempt, true, "oauth_401_refresh")
			res.Body.Close()

			if logRequests {
				fmt.Fprintf(os.Stderr, "%s %s [401, attempting token refresh]\n", req.Method, req.URL)
			}

			if err := c.forceTokenRefresh(ctx); err != nil {
				return nil, pkgerrors.Wrap(err, "failed to refresh token after 401")
			}

			// Recreate request body if needed for retry
			if req.GetBody != nil {
				newBody, err := req.GetBody()
				if err != nil {
					return nil, pkgerrors.Wrap(err, "failed to get request body for retry")
				}
				req.Body = newBody
			} else if req.ContentLength > 0 {
				// Original request had a body but GetBody not set - can't retry safely
				return nil, errors.New("cannot retry request: body was consumed and GetBody not available")
			}
			// ContentLength == 0 or -1 with no GetBody means no body or unknown,
			// which is fine for GET/DELETE requests

			// Retry once with new token (don't allow another 401 retry);
			// the retry sets the new Authorization header
			return c.doWithRetryWithAttempt(req, false, attempt)
		}

		c.logHTTPAttempt(ctx, req, res, nil, attemptDuration, attempt, false, "")
		break
	}

	return res, err
}

// MakePath crafts an API url from our configured base URL
func (c *Client) MakePath(format string, a ...any) string {
	return c.MakeValuesPath(nil, format, a...)
}

// MakeValuesPath crafts an API url from our configured base URL
func (c *Client) MakeValuesPath(values url.Values, format string, a ...any) string {
	base := strings.Trim(c.BaseURL, "/")
	subPath := strings.Trim(fmt.Sprintf(format, a...), "/")
	path := fmt.Sprintf("%s/%s", base, subPath)
	if len(values) == 0 {
		return path
	}
	return fmt.Sprintf("%s?%s", path, values.Encode())
}

func asHTTPCodeError(res *http.Response) error {
	if res.StatusCode/100 != 2 {
		return newHTTPError(res)
	}
	return nil
}

func newHTTPError(res *http.Response) *HTTPError {
	return &HTTPError{
		StatusCode: res.StatusCode,
		Status:     res.Status,
		Path:       res.Request.URL.Path,
	}
}

// ParseAPIResponse unmarshals an HTTP response into one of out response
// data structures
func ParseAPIResponse(dst any, res *http.Response) error {
	if res == nil || res.Body == nil {
		return fmt.Errorf("No response from server")
	}

	bodyReader := res.Body
	defer bodyReader.Close()

	body, err := ioutil.ReadAll(bodyReader)
	if err != nil {
		return pkgerrors.WithStack(err)
	}

	if dumpAPICalls {
		fmt.Fprintf(os.Stderr, "[response] %s\n", string(body))
	}

	intermediate := make(map[string]any)

	err = json.NewDecoder(bytes.NewReader(body)).Decode(&intermediate)
	if err != nil {
		if he := asHTTPCodeError(res); he != nil {
			return he
		}

		msg := fmt.Sprintf("JSON decode error: %s\n\nBody: %s\n\n", err.Error(), string(body))
		return errors.New(msg)
	}

	if errorsField, ok := intermediate["errors"]; ok {
		if errorsList, ok := errorsField.([]any); ok {
			var messages []string
			for _, el := range errorsList {
				if errorMessage, ok := el.(string); ok {
					messages = append(messages, errorMessage)
				}
			}
			if len(messages) > 0 {
				return &APIError{Messages: messages, StatusCode: res.StatusCode, Path: res.Request.URL.Path}
			}
		}
	}

	if he := asHTTPCodeError(res); he != nil {
		return he
	}

	intermediate = camelifyMap(intermediate)

	if dumpAPICalls {
		enc := json.NewEncoder(os.Stderr)
		enc.SetIndent("[intermediate] ", "  ")
		_ = enc.Encode(intermediate)
	}

	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		TagName: "json",
		Result:  dst,
		// see https://github.com/itchio/itch/issues/1549
		WeaklyTypedInput: true,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeHookFunc(time.RFC3339Nano),
			RawJSONHookFunc,
			GameHookFunc,
			UploadHookFunc,
		),
	})
	if err != nil {
		return pkgerrors.WithStack(err)
	}

	err = decoder.Decode(intermediate)
	if err != nil {
		msg := fmt.Sprintf("mapstructure decode error: %s\n\nBody: %#v\n\n", err.Error(), intermediate)
		return errors.New(msg)
	}

	if res.StatusCode != 200 {
		return newHTTPError(res)
	}

	return nil
}

// FindBuildFile looks for an uploaded file of the right type
// in a list of file. Returns nil if it can't find one.
func FindBuildFile(fileType BuildFileType, files []*BuildFile) *BuildFile {
	for _, f := range files {
		if f.Type == fileType && f.State == BuildFileStateUploaded {
			return f
		}
	}

	return nil
}

// FindBuildFileEx looks for an uploaded file of the right type
// and subtype in a list of file. Returns nil if it can't find one.
func FindBuildFileEx(fileType BuildFileType, fileSubType BuildFileSubType, files []*BuildFile) *BuildFile {
	for _, f := range files {
		if f.Type == fileType && f.SubType == fileSubType && f.State == BuildFileStateUploaded {
			return f
		}
	}

	return nil
}
