// Package atlassian holds the auth and API gateway helpers shared by the Atlassian Cloud sources (Jira, Confluence).
package atlassian

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
)

// GatewayURL is the root of the Atlassian API gateway; a var so tests can point it at a mock.
var GatewayURL = "https://api.atlassian.com/ex"

// GatewayBaseURL returns the gateway root for a product ("jira", "confluence") on the given site.
// Scoped tokens (e.g. service accounts) are rejected on the site URL and only work through it.
func GatewayBaseURL(product, cloudID string) string {
	return fmt.Sprintf("%s/%s/%s", GatewayURL, product, url.PathEscape(cloudID))
}

// SiteDomain expands a bare site name ("company") to its Atlassian Cloud domain.
func SiteDomain(host string) string {
	if !strings.Contains(host, ".") {
		return host + ".atlassian.net"
	}
	return host
}

// NewClient returns a client that authenticates with an account email and API token.
func NewClient(baseURL, email, apiToken string, opts ...httpclient.Option) *httpclient.Client {
	base := []httpclient.Option{
		httpclient.WithBaseURL(baseURL),
		httpclient.WithTimeout(60 * time.Second),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithAuth(httpclient.NewBasicAuth(email, apiToken)),
	}
	return httpclient.New(append(base, opts...)...)
}

// LookupCloudID resolves a site's cloud ID from its public tenant_info endpoint.
func LookupCloudID(ctx context.Context, siteURL string) (string, error) {
	client := httpclient.New(httpclient.WithTimeout(30*time.Second), httpclient.WithDebug(config.DebugMode))
	defer func() { _ = client.Close() }()

	var info struct {
		CloudID string `json:"cloudId"`
	}
	resp, err := client.R(ctx).Get(siteURL + "/_edge/tenant_info")
	if err != nil {
		return "", err
	}
	if !resp.IsSuccess() {
		return "", fmt.Errorf("status %d: %s", resp.StatusCode(), resp.String())
	}
	if err := resp.JSON(&info); err != nil {
		return "", err
	}
	if info.CloudID == "" {
		return "", errors.New("tenant_info returned no cloudId")
	}
	return info.CloudID, nil
}
