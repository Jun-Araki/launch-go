package httpclient

import (
	"context"
	"errors"
	"math"
	"math/rand"
	"net/http"
	"time"
)

// RetryableError is an interface for errors that can indicate retryability.
type RetryableError interface {
	error
	Retryable() bool
}

// RetryOptions configures retry behavior.
type RetryOptions struct {
	// MaxAttempts is the maximum number of attempts (including the initial request).
	// Default: 3
	MaxAttempts int

	// InitialDelay is the initial delay before the first retry.
	// Default: 100ms
	InitialDelay time.Duration

	// MaxDelay is the maximum delay between retries.
	// Default: 10s
	MaxDelay time.Duration

	// Multiplier is the factor by which the delay increases after each retry.
	// Default: 2.0
	Multiplier float64

	// Jitter adds randomness to the delay to prevent thundering herd.
	// Value between 0 and 1 (0 = no jitter, 1 = full jitter).
	// Default: 0.1
	Jitter float64

	// RetryIf is a custom function to determine if a request should be retried.
	// If nil, uses default retry logic (retry on 5xx and network errors).
	RetryIf func(resp *http.Response, err error) bool

	// OnRetry is called before each retry attempt.
	OnRetry func(attempt int, err error, delay time.Duration)
}

// DefaultRetryOptions returns sensible default retry options.
func DefaultRetryOptions() RetryOptions {
	return RetryOptions{
		MaxAttempts:  3,
		InitialDelay: 100 * time.Millisecond,
		MaxDelay:     10 * time.Second,
		Multiplier:   2.0,
		Jitter:       0.1,
	}
}

func normalizeRetryOptions(opts RetryOptions) RetryOptions {
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 3
	}
	if opts.InitialDelay <= 0 {
		opts.InitialDelay = 100 * time.Millisecond
	}
	if opts.MaxDelay <= 0 {
		opts.MaxDelay = 10 * time.Second
	}
	if opts.Multiplier <= 0 {
		opts.Multiplier = 2.0
	}
	return opts
}

// retryableError wraps an error to indicate it's retryable.
type retryableError struct {
	err error
}

func (e *retryableError) Error() string {
	return e.err.Error()
}

func (e *retryableError) Retryable() bool {
	return true
}

func (e *retryableError) Unwrap() error {
	return e.err
}

// NewRetryableError wraps an error to indicate it should be retried.
func NewRetryableError(err error) error {
	return &retryableError{err: err}
}

// IsRetryable checks if an error is marked as retryable.
func IsRetryable(err error) bool {
	var re RetryableError
	if errors.As(err, &re) {
		return re.Retryable()
	}

	// Check for HTTP errors
	if httpErr, ok := IsHTTPError(err); ok {
		return isRetryableStatusCode(httpErr.StatusCode)
	}

	return false
}

// isRetryableStatusCode checks if an HTTP status code should trigger a retry.
func isRetryableStatusCode(code int) bool {
	switch code {
	case http.StatusTooManyRequests, // 429
		http.StatusInternalServerError, // 500
		http.StatusBadGateway,          // 502
		http.StatusServiceUnavailable,  // 503
		http.StatusGatewayTimeout:      // 504
		return true
	default:
		return false
	}
}

// shouldRetry determines if a request should be retried based on the response and error.
func shouldRetry(opts *RetryOptions, resp *http.Response, err error) bool {
	if opts.RetryIf != nil {
		return opts.RetryIf(resp, err)
	}

	// Network errors are retryable
	if err != nil {
		// Don't retry context cancellation or deadline exceeded
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		return true
	}

	// Retry on specific status codes
	if resp != nil {
		return isRetryableStatusCode(resp.StatusCode)
	}

	return false
}

// calculateDelay calculates the delay for the given attempt using exponential backoff.
func calculateDelay(opts *RetryOptions, attempt int) time.Duration {
	// Exponential backoff: initialDelay * multiplier^attempt
	delay := float64(opts.InitialDelay) * math.Pow(opts.Multiplier, float64(attempt))

	// Apply max delay cap
	if delay > float64(opts.MaxDelay) {
		delay = float64(opts.MaxDelay)
	}

	// Apply jitter
	if opts.Jitter > 0 {
		jitterRange := delay * opts.Jitter
		jitter := (rand.Float64()*2 - 1) * jitterRange // Random value in [-jitterRange, +jitterRange]
		delay += jitter
	}

	// Ensure delay is not negative
	if delay < 0 {
		delay = 0
	}

	return time.Duration(delay)
}

// doWithRetry executes a request with retry logic.
func (c *Client) doWithRetry(req *http.Request) (*http.Response, error) {
	if c.retryOpts == nil {
		return c.httpClient.Do(req)
	}
	opts := normalizeRetryOptions(*c.retryOpts)

	for attempt := 0; ; attempt++ {
		if err := req.Context().Err(); err != nil {
			// No transport received the original body when canceled before
			// the first attempt; preserve http.Client.Do's cleanup contract.
			if attempt == 0 && req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
		// Send the original body once; recreate it only for subsequent attempts.
		// The transport owns and closes each body it receives.
		current := req
		if attempt > 0 {
			current = req.Clone(req.Context())
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				current.Body = body
			}
		}
		resp, err := c.httpClient.Do(current)
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		// The caller owns the final response, including its still-readable body.
		if attempt+1 == opts.MaxAttempts || !shouldRetry(&opts, resp, err) ||
			(req.Body != nil && req.GetBody == nil) {
			return resp, err
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		delay := calculateDelay(&opts, attempt)
		if opts.OnRetry != nil {
			retryErr := err
			if retryErr == nil && resp != nil {
				retryErr = &HTTPError{StatusCode: resp.StatusCode, Status: resp.Status}
			}
			opts.OnRetry(attempt+1, retryErr, delay)
		}
		timer := time.NewTimer(delay)
		select {
		case <-req.Context().Done():
			timer.Stop()
			return nil, req.Context().Err()
		case <-timer.C:
		}
	}
}

// Retry executes a function with retry logic.
func Retry(ctx context.Context, opts RetryOptions, fn func() error) error {
	_, err := RetryWithResult(ctx, opts, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

// RetryWithResult executes a function with retry logic that returns a result.
func RetryWithResult[T any](ctx context.Context, opts RetryOptions, fn func() (T, error)) (T, error) {
	var result T
	var lastErr error

	opts = normalizeRetryOptions(opts)

	for attempt := 0; attempt < opts.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		result, lastErr = fn()
		if lastErr == nil {
			return result, nil
		}

		// Check if error is retryable
		if !IsRetryable(lastErr) {
			return result, lastErr
		}

		// Don't delay after the last attempt
		if attempt < opts.MaxAttempts-1 {
			delay := calculateDelay(&opts, attempt)

			if opts.OnRetry != nil {
				opts.OnRetry(attempt+1, lastErr, delay)
			}

			// Wait before retrying
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return result, ctx.Err()
			case <-timer.C:
			}
		}
	}

	return result, lastErr
}
