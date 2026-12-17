package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Stub the transport boundary so these tests cannot make external requests.
// Track Close explicitly: io.NopCloser alone hides reads after Close.
type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Read(p []byte) (int, error) {
	if b.closed {
		return 0, errors.New("read after close")
	}
	return b.Reader.Read(p)
}
func (b *trackedBody) Close() error { b.closed = true; return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func responseFor(req *http.Request, status int, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: make(http.Header), Body: body, Request: req}
}

func TestClientRetryReplaysJSONRequestBody(t *testing.T) {
	var bodies []string
	var responseBodies []*trackedBody
	client := NewClient("https://provider.test", WithRetry(testRetryOptions()), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.NoError(t, req.Body.Close())
			bodies = append(bodies, string(body))
			status := http.StatusServiceUnavailable
			if len(bodies) == 2 {
				status = http.StatusNoContent
			}
			responseBody := &trackedBody{Reader: strings.NewReader("")}
			responseBodies = append(responseBodies, responseBody)
			return responseFor(req, status, responseBody), nil
		}),
	}))
	require.NoError(t, client.Post(t.Context(), "/", map[string]string{"name": "launch"}, nil))
	require.Equal(t, []string{`{"name":"launch"}`, `{"name":"launch"}`}, bodies)
	for _, body := range responseBodies {
		require.True(t, body.closed)
	}
}

func TestClientRetryDoesNotReplayUnrepeatableBody(t *testing.T) {
	attempts := 0
	body := &trackedBody{Reader: strings.NewReader("provider error")}
	client := NewClient("https://provider.test", WithRetry(testRetryOptions()), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			data, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, "payload", string(data))
			require.NoError(t, req.Body.Close())
			return responseFor(req, http.StatusServiceUnavailable, body), nil
		}),
	}))
	response, err := client.PostReq("/").WithRawBody(&oneShotReader{Reader: strings.NewReader("payload")}, "text/plain").DoResponse(t.Context())
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	require.Equal(t, 1, attempts)
}

func TestWithRetryDoesNotMutateSharedOptions(t *testing.T) {
	client := NewClient("https://provider.test", WithRetry(RetryOptions{}), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return responseFor(req, http.StatusNoContent, http.NoBody), nil
		}),
	}))
	require.NoError(t, client.Get(t.Context(), "/", nil))
	require.Equal(t, RetryOptions{}, *client.retryOpts)
}

func TestExhaustedRetriesPreserveProviderErrorBody(t *testing.T) {
	for _, attempts := range []int{1, 3} {
		t.Run(fmt.Sprint(attempts), func(t *testing.T) {
			var bodies []*trackedBody
			opts := testRetryOptions()
			opts.MaxAttempts = attempts
			client := NewClient("https://provider.test", WithRetry(opts), WithHTTPClient(&http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					body := &trackedBody{Reader: strings.NewReader(`{"error":"quota exceeded"}`)}
					bodies = append(bodies, body)
					return responseFor(req, http.StatusServiceUnavailable, body), nil
				}),
			}))
			err := client.Get(t.Context(), "/", nil)
			var providerErr *HTTPError
			require.ErrorAs(t, err, &providerErr)
			require.Equal(t, http.StatusServiceUnavailable, providerErr.StatusCode)
			require.JSONEq(t, `{"error":"quota exceeded"}`, providerErr.Body)
			require.Len(t, bodies, attempts)
			for _, body := range bodies {
				require.True(t, body.closed)
			}
		})
	}
}

func TestRawFinalRetryResponseRemainsOpen(t *testing.T) {
	var bodies []*trackedBody
	client := NewClient("https://provider.test", WithRetry(testRetryOptions()), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := &trackedBody{Reader: strings.NewReader("try later")}
			bodies = append(bodies, body)
			return responseFor(req, http.StatusServiceUnavailable, body), nil
		}),
	}))
	resp, err := client.DoRaw(t.Context(), http.MethodGet, "/", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Len(t, bodies, 2)
	require.True(t, bodies[0].closed)
	require.False(t, bodies[1].closed)
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "try later", string(data))
}

func TestRetryRecognizesWrappedHTTPError(t *testing.T) {
	err := fmt.Errorf("provider request: %w", &HTTPError{StatusCode: http.StatusServiceUnavailable})
	require.True(t, IsRetryable(err))
	httpErr, ok := IsHTTPError(err)
	require.True(t, ok)
	require.Equal(t, http.StatusServiceUnavailable, httpErr.StatusCode)
	require.False(t, IsRetryable(fmt.Errorf("provider request: %w", &HTTPError{StatusCode: http.StatusUnauthorized})))
}

func TestRetryStopsBeforeCallingCanceledWork(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := Retry(ctx, RetryOptions{}, func() error { t.Fatal("canceled work ran"); return nil })
	require.ErrorIs(t, err, context.Canceled)
}

func TestRetryBackoffAndCancellationWithoutSleeping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := RetryOptions{MaxAttempts: 4, InitialDelay: time.Second, MaxDelay: 2 * time.Second, Multiplier: 2}
		var delays []time.Duration
		opts.OnRetry = func(_ int, _ error, delay time.Duration) { delays = append(delays, delay) }
		start := time.Now()
		calls := 0
		result, err := RetryWithResult(ctx, opts, func() (string, error) {
			calls++
			if calls == 3 {
				cancel()
			}
			return "last result", NewRetryableError(errors.New("unavailable"))
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, "last result", result)
		require.Equal(t, 3, calls)
		require.Equal(t, []time.Duration{time.Second, 2 * time.Second, 2 * time.Second}, delays)
		require.Equal(t, 3*time.Second, time.Since(start))
	})
}

func testRetryOptions() RetryOptions {
	return RetryOptions{MaxAttempts: 2, InitialDelay: time.Nanosecond, MaxDelay: time.Nanosecond, Multiplier: 1}
}

type oneShotReader struct{ io.Reader }

func TestRetryClosesOriginalRequestBodyAndOnlyRecreatesForRetries(t *testing.T) {
	original := &trackedBody{Reader: strings.NewReader("payload")}
	recreated := &trackedBody{Reader: strings.NewReader("payload")}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://provider.test", original)
	require.NoError(t, err)
	replays := 0
	req.GetBody = func() (io.ReadCloser, error) { replays++; return recreated, nil }
	attempts := 0
	client := NewClient("https://provider.test", WithRetry(testRetryOptions()), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			data, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, "payload", string(data))
			require.NoError(t, req.Body.Close())
			status := http.StatusServiceUnavailable
			if attempts == 2 {
				status = http.StatusNoContent
			}
			return responseFor(req, status, http.NoBody), nil
		}),
	}))
	require.NoError(t, client.DoRequest(req, nil))
	require.Equal(t, 1, replays)
	require.True(t, original.closed)
	require.True(t, recreated.closed)
}

func TestRetryStopsWhenRequestBodyCannotBeRecreated(t *testing.T) {
	expected := errors.New("cannot reopen payload")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://provider.test", strings.NewReader("payload"))
	require.NoError(t, err)
	req.GetBody = func() (io.ReadCloser, error) { return nil, expected }
	attempts := 0
	responseBody := &trackedBody{Reader: strings.NewReader("retry")}
	client := NewClient("https://provider.test", WithRetry(testRetryOptions()), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			require.NoError(t, req.Body.Close())
			return responseFor(req, http.StatusServiceUnavailable, responseBody), nil
		}),
	}))
	require.ErrorIs(t, client.DoRequest(req, nil), expected)
	require.Equal(t, 1, attempts)
	require.True(t, responseBody.closed)
}

func TestCanceledHTTPRequestClosesBodyWithoutSending(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	body := &trackedBody{Reader: strings.NewReader("payload")}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://provider.test", body)
	require.NoError(t, err)
	client := NewClient("https://provider.test", WithRetry(testRetryOptions()), WithHTTPClient(&http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("canceled request reached the transport")
			return nil, context.Canceled
		}),
	}))
	require.ErrorIs(t, client.DoRequest(req, nil), context.Canceled)
	require.True(t, body.closed)
}

func TestClientRetryReportsFailureBeforeRetrying(t *testing.T) {
	transportErr := errors.New("connection reset")
	for _, failure := range []error{nil, transportErr} {
		name := "HTTP response"
		if failure != nil {
			name = "transport error"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := &trackedBody{Reader: strings.NewReader("try later")}
				opts := RetryOptions{MaxAttempts: 3, InitialDelay: time.Second}
				callbacks := 0
				opts.OnRetry = func(attempt int, err error, delay time.Duration) {
					callbacks++
					require.Equal(t, 1, attempt)
					require.Equal(t, time.Second, delay)
					if failure != nil {
						require.ErrorIs(t, err, failure)
						return
					}
					require.True(t, body.closed, "release failed response before waiting")
					var httpErr *HTTPError
					require.ErrorAs(t, err, &httpErr)
					require.Equal(t, http.StatusServiceUnavailable, httpErr.StatusCode)
					require.Equal(t, http.StatusText(http.StatusServiceUnavailable), httpErr.Status)
				}
				attempts := 0
				client := NewClient("https://provider.test", WithRetry(opts), WithHTTPClient(&http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						attempts++
						if attempts > 1 {
							return responseFor(req, http.StatusNoContent, http.NoBody), nil
						}
						if failure != nil {
							return nil, failure
						}
						return responseFor(req, http.StatusServiceUnavailable, body), nil
					}),
				}))
				start := time.Now()
				require.NoError(t, client.Get(t.Context(), "/", nil))
				require.Equal(t, 2, attempts)
				require.Equal(t, 1, callbacks)
				require.Equal(t, time.Second, time.Since(start))
			})
		})
	}
}

func TestClientRetryCancellationDuringBackoff(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		name, expectedErr := "canceled", context.Canceled
		if deadline {
			name, expectedErr = "deadline exceeded", context.DeadlineExceeded
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var ctx context.Context
				var cancel context.CancelFunc
				if deadline {
					ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				} else {
					ctx, cancel = context.WithCancel(t.Context())
					time.AfterFunc(time.Second, cancel)
				}
				defer cancel()
				requestBody := &trackedBody{Reader: strings.NewReader("payload")}
				responseBody := &trackedBody{Reader: strings.NewReader("try later")}
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://provider.test", requestBody)
				require.NoError(t, err)
				req.GetBody = func() (io.ReadCloser, error) {
					t.Fatal("canceled request body must not be recreated")
					return nil, errors.New("unexpected retry")
				}
				attempts := 0
				client := NewClient("https://provider.test", WithRetry(RetryOptions{
					MaxAttempts: 3, InitialDelay: time.Minute, MaxDelay: time.Minute,
				}), WithHTTPClient(&http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						attempts++
						require.NoError(t, req.Body.Close())
						return responseFor(req, http.StatusServiceUnavailable, responseBody), nil
					}),
				}))
				start := time.Now()
				require.ErrorIs(t, client.DoRequest(req, nil), expectedErr)
				require.Equal(t, 1, attempts)
				require.True(t, requestBody.closed)
				require.True(t, responseBody.closed)
				require.Equal(t, time.Second, time.Since(start))
			})
		})
	}
}

func TestRetryPreservesWrappedErrorsAndAttemptLimit(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		succeedOn int
		wantCalls int
	}{
		{name: "eventual success", status: http.StatusServiceUnavailable, succeedOn: 2, wantCalls: 2},
		{name: "terminal error", status: http.StatusUnauthorized, wantCalls: 1},
		{name: "exhausted", status: http.StatusServiceUnavailable, wantCalls: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failure := fmt.Errorf("provider request: %w", &HTTPError{StatusCode: tt.status, Body: "provider details"})
				calls := 0
				err := Retry(t.Context(), RetryOptions{MaxAttempts: 3, InitialDelay: time.Second}, func() error {
					calls++
					if calls == tt.succeedOn {
						return nil
					}
					return failure
				})
				if tt.succeedOn > 0 {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, failure)
				}
				require.Equal(t, tt.wantCalls, calls)
			})
		})
	}
}
