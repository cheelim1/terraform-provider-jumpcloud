package jumpcloud

import (
	"net/http"
	"time"

	jcapiv1 "github.com/TheJumpCloud/jcapi-go/v1"
	jcapiv2 "github.com/TheJumpCloud/jcapi-go/v2"
	"github.com/go-resty/resty/v2"
)

// rawClient is what the raw (non-SDK) helpers need to reach JumpCloud as the
// provider's configured identity: where to send the request, which default
// headers to carry, and the transport that authenticates it. The transport is
// what makes service-account auth work here -- a Bearer token is fetched and
// refreshed by it per request, so it can't be captured in Headers.
type rawClient struct {
	BasePath  string
	Headers   map[string]string
	Transport http.RoundTripper
}

func rawClientV2(c *jcapiv2.Configuration) rawClient {
	return rawClient{BasePath: c.BasePath, Headers: c.DefaultHeader, Transport: transportOf(c.HTTPClient)}
}

func rawClientV1(c *jcapiv1.Configuration) rawClient {
	return rawClient{BasePath: c.BasePath, Headers: c.DefaultHeader, Transport: transportOf(c.HTTPClient)}
}

// transportOf returns the client's transport. http.DefaultClient has none,
// which leaves resty on its own default transport.
func transportOf(c *http.Client) http.RoundTripper {
	if c == nil {
		return nil
	}
	return c.Transport
}

// withHeaders returns a copy that sends headers instead of the defaults.
func (r rawClient) withHeaders(headers map[string]string) rawClient {
	r.Headers = headers
	return r
}

// request builds a request carrying the provider configuration's default
// headers (x-api-key or none, plus x-org-id when configured), so raw calls are
// scoped to the same organization as SDK calls. A fresh resty client per call
// keeps SetTimeout off the provider's shared http.Client.
// Debug logging is deliberately off: resty's debug output includes request
// headers, which would write credentials to the TF_LOG output.
func (r rawClient) request(timeout time.Duration) *resty.Request {
	client := resty.New().SetTimeout(timeout)
	if r.Transport != nil {
		client.SetTransport(r.Transport)
	}
	req := client.R().SetHeader("Accept", "application/json")
	for k, v := range r.Headers {
		if v != "" {
			req.SetHeader(k, v)
		}
	}
	return req
}
