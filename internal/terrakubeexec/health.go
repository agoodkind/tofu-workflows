// Application health checks run after OpenTofu applies deployment changes.

package terrakubeexec

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const (
	healthScheme         = "https"
	healthTimeout        = 2 * time.Minute
	healthRequestTimeout = 5 * time.Second
	healthRetryInterval  = 5 * time.Second
	cacheControlHeader   = "Cache-Control"
	cacheControlNoCache  = "no-cache"
)

var (
	errHealthURL = errors.New(
		"set post_apply_health_url to an HTTPS endpoint without credentials, query, or fragment",
	)
)

type healthStatusError int

func (status healthStatusError) Error() string {
	return fmt.Sprintf("endpoint returned HTTP %d", status)
}

func parseHealthURL(endpoint string) (*url.URL, error) {
	if endpoint == "" {
		return nil, nil
	}

	address, err := url.Parse(endpoint)
	if err != nil || address.Scheme != healthScheme || address.Hostname() == "" ||
		address.User != nil || address.RawQuery != "" || address.ForceQuery || address.Fragment != "" {
		return nil, errHealthURL
	}

	return address, nil
}

func newHealthCheck(address *url.URL) func(context.Context) error {
	if address == nil {
		return nil
	}

	client := &http.Client{
		Timeout: healthRequestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return func(ctx context.Context) error { return waitForHealth(ctx, client, address) }
}

func waitForHealth(ctx context.Context, client *http.Client, address *url.URL) error {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	ticker := time.NewTicker(healthRetryInterval)
	defer ticker.Stop()

	for {
		err := checkHealthEndpoint(ctx, client, address)
		if err == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return executionError(
				"wait for application endpoint to return HTTP 200",
				errors.Join(ctx.Err(), err),
			)
		case <-ticker.C:
		}
	}
}

func checkHealthEndpoint(ctx context.Context, client *http.Client, address *url.URL) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return executionError("create application health request", err)
	}

	request.Header.Set(cacheControlHeader, cacheControlNoCache)
	response, err := client.Do(request)
	if err != nil {
		return executionError("send application health request", err)
	}

	if err := response.Body.Close(); err != nil {
		return executionError("close application health response", err)
	}

	if response.StatusCode != http.StatusOK {
		return healthStatusError(response.StatusCode)
	}

	return nil
}
