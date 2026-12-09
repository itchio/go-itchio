package itchio

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/itchio/httpkit/eos"
	"github.com/itchio/httpkit/eos/option"
	"github.com/itchio/httpkit/htfs"
	pkgerrors "github.com/pkg/errors"
)

// Downloads are API requests that redirect to the file: signed storage for
// hosted files, or whatever URL the developer gave for an external upload.
// The client authenticates the API request with a header and never puts
// credentials in a URL. Redirects never carry the header or a Referer (see
// httpkit/redirect), whatever host or scheme they point to.

// UploadDownloadParams : params for OpenUploadDownload and ResolveUploadDownload
type UploadDownloadParams struct {
	UploadID int64

	// Optional
	UUID string

	// Optional
	Credentials GameCredentials

	// Optional
	Probe bool
}

func (c *Client) uploadDownloadURL(p UploadDownloadParams) string {
	q := NewQuery(c, "uploads/%d/download", p.UploadID)
	q.AddGameCredentials(p.Credentials)
	q.AddStringIfNonEmpty("uuid", p.UUID)
	q.AddBoolIfTrue("probe", p.Probe)
	return q.URL()
}

// BuildDownloadParams : params for OpenBuildDownload and ResolveBuildDownload
type BuildDownloadParams struct {
	BuildID int64
	Type    BuildFileType

	// Optional: Defaults to BuildFileSubTypeDefault
	SubType BuildFileSubType

	// Optional
	UUID string

	// Optional
	Credentials GameCredentials

	// Optional
	Probe bool
}

func (c *Client) buildDownloadURL(p BuildDownloadParams) string {
	subType := p.SubType
	if subType == "" {
		subType = BuildFileSubTypeDefault
	}

	q := NewQuery(c, "builds/%d/download/%s/%s", p.BuildID, p.Type, subType)
	q.AddGameCredentials(p.Credentials)
	q.AddStringIfNonEmpty("uuid", p.UUID)
	q.AddBoolIfTrue("probe", p.Probe)
	return q.URL()
}

// BuildFileDownloadParams : params for OpenBuildFileDownload and ResolveBuildFileDownload
type BuildFileDownloadParams struct {
	BuildID int64
	FileID  int64
}

func (c *Client) buildFileDownloadURL(p BuildFileDownloadParams) string {
	q := NewQuery(c, "/wharf/builds/%d/files/%d/download", p.BuildID, p.FileID)
	return q.URL()
}

//-------------------------------------------------------

// OpenUploadDownload opens an upload as a seekable remote file. See
// openDownload for how the file is fetched.
func (c *Client) OpenUploadDownload(ctx context.Context, p UploadDownloadParams, opts ...option.Option) (eos.File, error) {
	return c.openDownload(ctx, c.uploadDownloadURL(p), opts...)
}

// OpenBuildDownload opens a build file (archive, patch, signature...) as a
// seekable remote file. See openDownload for how the file is fetched.
func (c *Client) OpenBuildDownload(ctx context.Context, p BuildDownloadParams, opts ...option.Option) (eos.File, error) {
	return c.openDownload(ctx, c.buildDownloadURL(p), opts...)
}

// OpenBuildFileDownload opens a wharf build file as a seekable remote file.
// See openDownload for how the file is fetched.
func (c *Client) OpenBuildFileDownload(ctx context.Context, p BuildFileDownloadParams, opts ...option.Option) (eos.File, error) {
	return c.openDownload(ctx, c.buildFileDownloadURL(p), opts...)
}

// openDownload opens apiURL with eos. Every connection the file makes
// requests apiURL with the client's credentials and follows the redirect
// to the file without them; the URL is never renewed. ctx governs the
// file's whole life. The client's HTTPClient is used unless opts set
// another.
func (c *Client) openDownload(ctx context.Context, apiURL string, opts ...option.Option) (eos.File, error) {
	res := htfs.Resource{
		GetURL:         func(context.Context) (string, error) { return apiURL, nil },
		PrepareRequest: c.authorizeRequest,
	}
	if c.HTTPClient != nil {
		// without one, eos's default client (with timeouts) is used
		opts = append([]option.Option{option.WithHTTPClient(c.HTTPClient)}, opts...)
	}
	return eos.OpenResource(ctx, res, opts...)
}

//-------------------------------------------------------

// ResolveUploadDownload asks the API where an upload can be downloaded from
// and returns that URL, without following it. See resolveDownload.
func (c *Client) ResolveUploadDownload(ctx context.Context, p UploadDownloadParams) (string, error) {
	return c.resolveDownload(ctx, c.uploadDownloadURL(p))
}

// ResolveBuildDownload asks the API where a build file can be downloaded
// from and returns that URL, without following it. See resolveDownload.
func (c *Client) ResolveBuildDownload(ctx context.Context, p BuildDownloadParams) (string, error) {
	return c.resolveDownload(ctx, c.buildDownloadURL(p))
}

// ResolveBuildFileDownload asks the API where a wharf build file can be
// downloaded from and returns that URL, without following it. See
// resolveDownload.
func (c *Client) ResolveBuildFileDownload(ctx context.Context, p BuildFileDownloadParams) (string, error) {
	return c.resolveDownload(ctx, c.buildFileDownloadURL(p))
}

// maxErrorBodySize is how much of an unexpected response's body an
// HTTPError keeps.
const maxErrorBodySize = 1024

// resolveDownload sends an authenticated GET to apiURL (with the client's
// usual retries) and returns the redirect target. Signed storage URLs
// expire, often within a minute, so use the result right away. A response
// that isn't a redirect is returned as an *HTTPError with its headers and
// the start of its body.
func (c *Client) resolveDownload(ctx context.Context, apiURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
	if err != nil {
		return "", pkgerrors.WithStack(err)
	}

	hc := http.DefaultClient
	if c.HTTPClient != nil {
		hc = c.HTTPClient
	}
	noFollow := *hc
	noFollow.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	cc := *c
	cc.HTTPClient = &noFollow

	res, err := cc.Do(req)
	if err != nil {
		return "", pkgerrors.WithStack(err)
	}
	defer res.Body.Close()

	if res.StatusCode/100 == 3 {
		if loc, err := res.Location(); err == nil {
			return loc.String(), nil
		}
	}

	body, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBodySize))
	he := newHTTPError(res)
	he.Header = res.Header.Clone()
	he.Body = body
	return "", he
}

//-------------------------------------------------------

// authorizeRequest adds the client's credentials to req, refreshing an
// OAuth token first if it's about to expire. It refuses, with an error, a
// request that isn't for the client's API server (same scheme and host as
// BaseURL), so credentials can't be sent anywhere else.
func (c *Client) authorizeRequest(req *http.Request) error {
	if err := c.checkAPIRequest(req); err != nil {
		return err
	}

	ctx := req.Context()
	// token refresh requests carry the refresh token in their body, and
	// must not themselves trigger a refresh
	if shouldSkipOAuthRefresh(ctx) {
		req.Header.Set("Authorization", c.Key)
		return nil
	}

	if c.isOAuthClient() {
		if err := c.refreshTokenIfNeeded(ctx); err != nil {
			return pkgerrors.Wrap(err, "failed to refresh token")
		}
	}
	req.Header.Set("Authorization", c.getAuthHeader())
	return nil
}

// checkAPIRequest returns an error unless req is for the API server at
// c.BaseURL.
func (c *Client) checkAPIRequest(req *http.Request) error {
	base, err := url.Parse(c.BaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return fmt.Errorf("itchio: client has an invalid BaseURL (%q), not sending credentials", c.BaseURL)
	}
	if req.URL == nil {
		return fmt.Errorf("itchio: request has no URL, not sending credentials")
	}

	sameServer := strings.EqualFold(req.URL.Scheme, base.Scheme) &&
		strings.EqualFold(req.URL.Host, base.Host) &&
		(req.Host == "" || strings.EqualFold(req.Host, base.Host))
	if !sameServer {
		target := req.URL.Scheme + "://" + req.URL.Host
		if req.Host != "" && req.Host != req.URL.Host {
			target += " (Host: " + req.Host + ")"
		}
		return fmt.Errorf("itchio: refusing to send credentials to %s, which isn't the API server %s://%s", target, base.Scheme, base.Host)
	}
	return nil
}
