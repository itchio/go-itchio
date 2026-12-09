package itchio

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itchio/httpkit/eos/option"
	"github.com/itchio/httpkit/htfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

var fileContents = []byte("0123456789abcdefghijklmnopqrstuvwxyz")

// assertNoCredentials fails if r carries anything a download redirect must
// not forward.
func assertNoCredentials(t *testing.T, r *http.Request) {
	t.Helper()
	for _, h := range []string{"Authorization", "Referer", "Proxy-Authorization"} {
		assert.Empty(t, r.Header.Get(h), "%s sent to %s%s", h, r.Host, r.URL.Path)
	}
	assert.NotContains(t, r.URL.RawQuery, "api_key")
}

func serveFile(w http.ResponseWriter, r *http.Request) {
	http.ServeContent(w, r, "file.bin", time.Time{}, strings.NewReader(string(fileContents)))
}

// newDownloadTestClient returns a client for an API server over TLS: only
// the client's own HTTPClient trusts its certificate, so a download that
// works proves it went through that client.
func newDownloadTestClient(t *testing.T, api *httptest.Server, key string) *Client {
	t.Helper()
	c := ClientWithKey(key)
	c.SetServer(api.URL)
	c.HTTPClient = api.Client()
	c.RetryPatterns = nil
	c.Limiter = rate.NewLimiter(rate.Inf, 1)
	return c
}

// The scenario Go's net/http gets wrong on its own: an external upload
// pointing at the API's own hostname, over plain http. Go keeps
// Authorization on redirects to the same hostname.
func TestOpenDownloadSameHostnameHTTPRedirect(t *testing.T) {
	var storageHits atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageHits.Add(1)
		assertNoCredentials(t, r)
		serveFile(w, r)
	}))
	defer storage.Close()

	var apiHits atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		assert.Equal(t, "/uploads/42/download", r.URL.Path)
		assert.Equal(t, "KEY", r.Header.Get("Authorization"))
		assert.NotContains(t, r.URL.RawQuery, "api_key")
		assert.Equal(t, "u-1", r.URL.Query().Get("uuid"))
		// same hostname (127.0.0.1), http, attacker-chosen path
		http.Redirect(w, r, storage.URL+"/steal", http.StatusFound)
	}))
	defer api.Close()

	c := newDownloadTestClient(t, api, "KEY")
	f, err := c.OpenUploadDownload(context.Background(), UploadDownloadParams{UploadID: 42, UUID: "u-1"})
	require.NoError(t, err)
	defer f.Close()

	data, err := io.ReadAll(f)
	require.NoError(t, err)
	assert.Equal(t, fileContents, data)
	assert.Greater(t, apiHits.Load(), int32(0))
	assert.Greater(t, storageHits.Load(), int32(0))
}

// An external upload pointing back at the API server itself, same scheme
// and host, another path.
func TestOpenDownloadSameHostRedirect(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/builds/7/download/archive/default":
			assert.Equal(t, "KEY", r.Header.Get("Authorization"))
			http.Redirect(w, r, "/other", http.StatusFound)
		case "/other":
			assertNoCredentials(t, r)
			serveFile(w, r)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()

	c := newDownloadTestClient(t, api, "KEY")
	f, err := c.OpenBuildDownload(context.Background(), BuildDownloadParams{BuildID: 7, Type: BuildFileTypeArchive})
	require.NoError(t, err)
	defer f.Close()

	data, err := io.ReadAll(f)
	require.NoError(t, err)
	assert.Equal(t, fileContents, data)
}

func TestOpenBuildFileDownloadBadKey(t *testing.T) {
	var sawRequest atomic.Bool
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawRequest.Store(true)
		assert.Equal(t, "/wharf/builds/7/files/9/download", r.URL.Path)
		assert.Equal(t, "BAD", r.Header.Get("Authorization"))
		assert.Empty(t, r.URL.RawQuery, "credentials must not be in the URL")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer api.Close()

	c := newDownloadTestClient(t, api, "BAD")
	_, err := c.OpenBuildFileDownload(context.Background(), BuildFileDownloadParams{BuildID: 7, FileID: 9})
	require.True(t, sawRequest.Load())
	var se *htfs.ServerError
	require.ErrorAs(t, err, &se, "a refused download is reported as it was before: an htfs.ServerError")
	assert.Equal(t, http.StatusForbidden, se.StatusCode)
	assert.NotContains(t, err.Error(), "BAD")
}

// With retries exhausted, a 503 comes back right away with its body
// readable, instead of after one more backoff sleep with a closed body.
func TestResolveDownloadFinal503(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("overloaded"))
	}))
	defer api.Close()

	c := newDownloadTestClient(t, api, "KEY")
	c.RetryPatterns = nil

	start := time.Now()
	_, err := c.ResolveUploadDownload(context.Background(), UploadDownloadParams{UploadID: 1})
	elapsed := time.Since(start)

	he, ok := AsHTTPError(err)
	require.True(t, ok, "want an HTTPError, got %v", err)
	assert.Equal(t, http.StatusServiceUnavailable, he.StatusCode)
	assert.Equal(t, "overloaded", string(he.Body))
	assert.Less(t, elapsed, 200*time.Millisecond)
}

func TestOpenDownloadRefreshesOAuthToken(t *testing.T) {
	var refreshes atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			refreshes.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accessToken":"refreshed","refreshToken":"rotated","expiresIn":3600}`))
		case "/uploads/1/download":
			assert.Equal(t, "Bearer refreshed", r.Header.Get("Authorization"))
			http.Redirect(w, r, "/file", http.StatusFound)
		case "/file":
			assertNoCredentials(t, r)
			serveFile(w, r)
		}
	}))
	defer api.Close()

	c := newTestOAuthClient(t, api, &OAuthCredentials{
		AccessToken:  "stale",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(10 * time.Second),
	}, OAuthConfig{ClientID: "client-123"})
	c.Limiter = rate.NewLimiter(rate.Inf, 1)

	f, err := c.OpenUploadDownload(context.Background(), UploadDownloadParams{UploadID: 1})
	require.NoError(t, err)
	defer f.Close()
	data, err := io.ReadAll(f)
	require.NoError(t, err)
	assert.Equal(t, fileContents, data)
	assert.EqualValues(t, 1, refreshes.Load())
}

func TestResolveDownload(t *testing.T) {
	var storageHits atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		storageHits.Add(1)
	}))
	defer storage.Close()

	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "KEY", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/builds/7/download/patch/optimized":
			http.Redirect(w, r, storage.URL+"/signed?sig=abc", http.StatusFound)
		case "/uploads/1/download":
			w.Header().Set("X-Debug", "nope")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
		}
	}))
	defer api.Close()

	c := newDownloadTestClient(t, api, "KEY")

	loc, err := c.ResolveBuildDownload(context.Background(), BuildDownloadParams{
		BuildID: 7,
		Type:    BuildFileTypePatch,
		SubType: BuildFileSubTypeOptimized,
	})
	require.NoError(t, err)
	assert.Equal(t, storage.URL+"/signed?sig=abc", loc)
	assert.EqualValues(t, 0, storageHits.Load(), "Resolve must not follow the redirect")

	_, err = c.ResolveUploadDownload(context.Background(), UploadDownloadParams{UploadID: 1})
	he, ok := AsHTTPError(err)
	require.True(t, ok, "want an HTTPError, got %v", err)
	assert.Equal(t, http.StatusBadGateway, he.StatusCode)
	assert.Equal(t, "nope", he.Header.Get("X-Debug"))
	assert.Len(t, he.Body, maxErrorBodySize)
}

// Regular API calls strip credentials from redirects too.
func TestDoStripsCredentialsOnRedirect(t *testing.T) {
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/profile":
			assert.Equal(t, "KEY", r.Header.Get("Authorization"))
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/elsewhere":
			assertNoCredentials(t, r)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer api.Close()

	c := newDownloadTestClient(t, api, "KEY")
	res, err := c.Get(context.Background(), c.MakePath("/profile"))
	require.NoError(t, err)
	res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)
}

func TestAuthorizeRequestOnlyForAPIServer(t *testing.T) {
	c := ClientWithKey("KEY")
	c.SetServer("https://api.itch.io")

	allowed := []string{
		"https://api.itch.io/profile",
		"https://API.itch.io/uploads/1/download",
	}
	for _, u := range allowed {
		req, err := http.NewRequest("GET", u, nil)
		require.NoError(t, err)
		assert.NoError(t, c.authorizeRequest(req), u)
		assert.Equal(t, "KEY", req.Header.Get("Authorization"), u)
	}

	refused := []string{
		"http://api.itch.io/profile",
		"https://api.itch.io.evil.com/profile",
		"https://evil.com/profile",
		"https://api.itch.io:8443/profile",
		"https://itch.io/profile",
	}
	for _, u := range refused {
		req, err := http.NewRequest("GET", u, nil)
		require.NoError(t, err)
		assert.Error(t, c.authorizeRequest(req), u)
		assert.Empty(t, req.Header.Get("Authorization"), u)
	}

	req, err := http.NewRequest("GET", "https://api.itch.io/profile", nil)
	require.NoError(t, err)
	req.Host = "evil.com"
	assert.Error(t, c.authorizeRequest(req))
	assert.Empty(t, req.Header.Get("Authorization"))

	for _, base := range []string{"", "api.itch.io", "::"} {
		c.BaseURL = base
		req, err := http.NewRequest("GET", "https://api.itch.io/profile", nil)
		require.NoError(t, err)
		assert.Error(t, c.authorizeRequest(req), "BaseURL %q", base)
		assert.Empty(t, req.Header.Get("Authorization"))
	}
}

type countingTransport struct {
	inner http.RoundTripper
	count atomic.Int32
}

func (ct *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ct.count.Add(1)
	return ct.inner.RoundTrip(req)
}

// A client without an HTTPClient downloads with eos's default client
// (which has timeouts), not http.DefaultClient.
func TestOpenDownloadWithoutHTTPClientUsesEOSDefault(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(serveFile))
	defer api.Close()

	previous := option.DefaultSettings().HTTPClient
	ct := &countingTransport{inner: http.DefaultTransport}
	option.SetDefaultHTTPClient(&http.Client{Transport: ct})
	defer option.SetDefaultHTTPClient(previous)

	c := &Client{Key: "KEY", BaseURL: api.URL}
	f, err := c.OpenUploadDownload(context.Background(), UploadDownloadParams{UploadID: 1})
	require.NoError(t, err)
	defer f.Close()
	_, err = io.ReadAll(f)
	require.NoError(t, err)
	assert.Greater(t, ct.count.Load(), int32(0))
}

// A 401 from wherever a redirect points must not make the client refresh
// its OAuth token.
func TestNoOAuthRefreshOn401FromRedirectTarget(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertNoCredentials(t, r)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer other.Close()

	var refreshes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			refreshes.Add(1)
			_, _ = w.Write([]byte(`{"accessToken":"new","refreshToken":"r2","expiresIn":3600}`))
		default:
			http.Redirect(w, r, other.URL+"/x", http.StatusFound)
		}
	}))
	defer api.Close()

	c := newTestOAuthClient(t, api, &OAuthCredentials{
		AccessToken:  "access",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(time.Hour),
	}, OAuthConfig{ClientID: "client-123"})
	c.Limiter = rate.NewLimiter(rate.Inf, 1)

	res, err := c.Get(context.Background(), c.MakePath("/profile"))
	require.NoError(t, err)
	res.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode)
	assert.EqualValues(t, 0, refreshes.Load())
}
