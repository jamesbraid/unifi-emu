package adopt

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// retrier is the transport of the client every adopt call goes through. It
// sends each attempt through session, which keeps the cookie jar, the CSRF
// sniffing and the per-request timeout, and retries the answers a controller
// gives while it is busy or still starting: transport errors, 429 and 5xx
// other than 501. Between attempts it waits as long as a Retry-After header
// asks, or else backs off exponentially from waitMin to waitMax.
//
// UniFi OS rate-limits logins across the whole console and answers 429 with
// Retry-After, and a controller that is still starting refuses connections or
// answers 502/503, so without this a container started alongside its
// controller would fail its first login. The request's context is the real
// deadline; maxAttempts only stops a runaway.
type retrier struct {
	session          *http.Client
	waitMin, waitMax time.Duration
	maxAttempts      int
}

func (r *retrier) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	// Each attempt needs the body afresh. Every caller here builds its
	// request from a bytes.Reader, so GetBody is set and nothing is copied.
	getBody := req.GetBody
	if req.Body != nil && req.Body != http.NoBody {
		if getBody == nil {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				_ = req.Body.Close()
				return nil, err
			}
			getBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		}
		_ = req.Body.Close()
	}
	for attempt := 0; ; attempt++ {
		try := req.Clone(ctx)
		if getBody != nil {
			body, err := getBody()
			if err != nil {
				return nil, err
			}
			try.Body = body
		}
		resp, err := r.session.Do(try)
		if ctx.Err() != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return nil, ctx.Err()
		}
		if !retryable(resp, err) || attempt+1 >= r.maxAttempts {
			// The client calling this wraps the error in a *url.Error of its
			// own, so unwrap the session's to say the URL once.
			var uerr *url.Error
			if errors.As(err, &uerr) {
				err = uerr.Err
			}
			return resp, err
		}
		wait := r.backoff(attempt, resp)
		if resp != nil {
			// Drain a little so the connection can be reused.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// retryable reports whether an answer is worth asking for again. A transport
// error usually is: the controller is not listening yet, or dropped the
// connection while restarting. The exceptions are the errors that a second
// attempt would only repeat.
func retryable(resp *http.Response, err error) bool {
	if err != nil {
		msg := err.Error()
		return !strings.Contains(msg, "unsupported protocol scheme") &&
			!strings.Contains(msg, "stopped after") // too many redirects
	}
	return resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode >= 500 && resp.StatusCode != http.StatusNotImplemented
}

// backoff is how long to wait before the attempt after attempt (counted from
// zero). A Retry-After header wins, so a rate-limited login waits exactly as
// long as the console asked and no longer; it is not capped at waitMax, which
// would only spend another attempt on a certain 429. The request's context
// still bounds it.
func (r *retrier) backoff(attempt int, resp *http.Response) time.Duration {
	if resp != nil {
		if d, ok := retryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
			return d
		}
	}
	wait := r.waitMin
	for range attempt {
		if wait >= r.waitMax/2 {
			return r.waitMax
		}
		wait *= 2
	}
	return min(wait, r.waitMax)
}

// retryAfter parses a Retry-After value, either delay-seconds or an HTTP
// date, into a wait from now. A date already past means no wait.
func retryAfter(v string, now time.Time) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0), true
	}
	return 0, false
}
