package terrakubeexec

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
)

const testHealthEndpoint = "https://shop.example/healthz"

type healthTransport func(*http.Request) (*http.Response, error)

func (transport healthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestHealthCheckRetriesUntilEndpointIsReady(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			requests := 0
			client, address := testHealthClient(
				t,
				func() int {
					requests++
					if requests == 1 {
						return http.StatusServiceUnavailable
					}

					return http.StatusOK
				},
			)

			if err := waitForHealth(t.Context(), client, address); err != nil || requests != 2 {
				t.Fatalf("health verification made %d requests and returned %v", requests, err)
			}
		},
	)
}

func TestHealthCheckReportsUnhealthyEndpoint(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			client, address := testHealthClient(
				t,
				func() int { return http.StatusServiceUnavailable },
			)
			err := waitForHealth(t.Context(), client, address)
			if !errors.Is(
				err,
				context.DeadlineExceeded,
			) || !strings.Contains(err.Error(), "HTTP 503") {
				t.Fatalf("expected deadline and unhealthy status, got %v", err)
			}
		},
	)
}

func testHealthClient(t *testing.T, status func() int) (*http.Client, *url.URL) {
	t.Helper()
	address, err := url.Parse(testHealthEndpoint)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: healthTransport(func(request *http.Request) (*http.Response, error) {
			if request.Method != http.MethodGet || request.URL.String() != testHealthEndpoint ||
				request.Header.Get(cacheControlHeader) != cacheControlNoCache {
				t.Fatalf("unexpected health request: %s %s", request.Method, request.URL)
			}

			return &http.Response{StatusCode: status(), Body: http.NoBody}, nil
		}),
	}

	return client, address
}
