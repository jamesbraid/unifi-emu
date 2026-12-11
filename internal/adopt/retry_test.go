package adopt

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRetrierResendsTheBody covers the case a status-code retry is for: a
// rate-limited or restarting controller answers 429 and 503 before it answers
// properly, and each attempt must carry the whole request body again, or the
// login that finally gets through arrives empty.
func TestRetrierResendsTheBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		n := len(bodies)
		mu.Unlock()
		switch n {
		case 1:
			w.Header().Set("Retry-After", "0")
			http.Error(w, "slow down", http.StatusTooManyRequests)
		case 2:
			http.Error(w, "restarting", http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte("ok"))
		}
	}))
	t.Cleanup(srv.Close)

	c := newClient(srv.URL, Classic, time.Millisecond, 2*time.Millisecond)
	status, reply, err := c.DoRaw(waitCtx(t, 5*time.Second), http.MethodPost, "/api/x", map[string]string{"k": "v"})
	if err != nil || status != http.StatusOK || string(reply) != "ok" {
		t.Fatalf("DoRaw = %d %q %v, want 200 \"ok\"", status, reply, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("controller saw %d attempts, want 3", len(bodies))
	}
	for i, b := range bodies {
		if b != `{"k":"v"}` {
			t.Errorf("attempt %d carried body %q", i+1, b)
		}
	}
}

// TestRetrierLeavesFinalAnswersAlone: a 4xx or a 501 will come back the same
// however often it is asked, so the caller gets it on the first attempt.
func TestRetrierLeavesFinalAnswersAlone(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusNotImplemented} {
		var mu sync.Mutex
		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			attempts++
			mu.Unlock()
			w.WriteHeader(code)
		}))
		c := newClient(srv.URL, Classic, time.Millisecond, 2*time.Millisecond)
		status, _, err := c.DoRaw(waitCtx(t, 5*time.Second), http.MethodGet, "/api/x", nil)
		srv.Close()
		if err != nil || status != code {
			t.Errorf("HTTP %d: DoRaw = %d %v", code, status, err)
		}
		if attempts != 1 {
			t.Errorf("HTTP %d: controller saw %d attempts, want 1", code, attempts)
		}
	}
}

// TestRetrierStopsAtTheContext: the caller's deadline ends the waiting, even
// one a Retry-After header says to outlast.
func TestRetrierStopsAtTheContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	c := newClient(srv.URL, Classic, time.Millisecond, 2*time.Millisecond)
	start := time.Now()
	_, _, err := c.DoRaw(waitCtx(t, 200*time.Millisecond), http.MethodGet, "/api/x", nil)
	if err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("err = %v, want the context's deadline", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("gave up after %s; the context should have ended it at 200ms", elapsed)
	}
	if strings.Count(err.Error(), srv.URL) != 1 {
		t.Errorf("err = %q, want the URL named once", err)
	}
}

func TestRetrierBackoff(t *testing.T) {
	r := &retrier{waitMin: time.Second, waitMax: 30 * time.Second}
	limited := func(v string) *http.Response {
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {v}}}
	}
	cases := []struct {
		name    string
		attempt int
		resp    *http.Response
		want    time.Duration
	}{
		{"first retry", 0, nil, time.Second},
		{"doubles", 3, nil, 8 * time.Second},
		{"caps at waitMax", 5, nil, 30 * time.Second},
		{"stays capped", 500, nil, 30 * time.Second},
		{"Retry-After seconds", 0, limited("7"), 7 * time.Second},
		{"Retry-After beyond waitMax", 0, limited("120"), 120 * time.Second},
		{"Retry-After unparsable", 1, limited("soon"), 2 * time.Second},
		{"Retry-After negative", 1, limited("-1"), 2 * time.Second},
	}
	for _, tc := range cases {
		if got := r.backoff(tc.attempt, tc.resp); got != tc.want {
			t.Errorf("%s: backoff = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestRetryAfterDate(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	if d, ok := retryAfter(now.Add(90*time.Second).Format(http.TimeFormat), now); !ok || d != 90*time.Second {
		t.Errorf("date 90s ahead = %s %v, want 1m30s", d, ok)
	}
	if d, ok := retryAfter(now.Add(-time.Minute).Format(http.TimeFormat), now); !ok || d != 0 {
		t.Errorf("date in the past = %s %v, want 0", d, ok)
	}
}

// TestRetrierSendsBodiesWithoutGetBody covers a request body the retrier has
// to buffer itself, because nothing can recreate it.
func TestRetrierSendsBodiesWithoutGetBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		first := len(bodies) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(srv.Close)

	c := newClient(srv.URL, Classic, time.Millisecond, 2*time.Millisecond)
	req, err := http.NewRequestWithContext(waitCtx(t, 5*time.Second), http.MethodPost, srv.URL,
		io.NopCloser(bytes.NewBufferString("payload")))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || bodies[0] != "payload" || bodies[1] != "payload" {
		t.Errorf("controller saw bodies %q, want the payload twice", bodies)
	}
}
