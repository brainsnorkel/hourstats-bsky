package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bluesky-social/indigo/atproto/atclient"
	lexutil "github.com/bluesky-social/indigo/lex/util"
)

const (
	// rateLimitMargin is how far past the next wall-clock minute a retry
	// waits. The moved PDS reports "1200;w=60" windows aligned to the minute,
	// and every observed recovery came just after a minute boundary.
	rateLimitMargin = 2 * time.Second
	// rateLimitBudget caps the sum of rate-limit sleeps on one BlueskyClient
	// (one client per cycle or job). It is a total of sleeps, not a
	// wall-clock window.
	rateLimitBudget = 180 * time.Second
	// rateLimitReserve is the least time that must be left before the
	// context's deadline once the wait is over, so no attempt starts close
	// enough to the deadline to be cancelled mid-flight after the server
	// committed the record.
	rateLimitReserve = 20 * time.Second
	// rateLimitMaxRetries is how many times one call is retried after a 429.
	rateLimitMaxRetries = 1
)

// Outcomes of one 429, as carried on RateLimitHit.Outcome. The give-ups are
// decided in this order: the call has used its retries; its body is a reader
// that cannot be rewound, so a retry would send it empty; the wait would take
// the client's sleeps past rateLimitBudget; the wait would leave less than
// rateLimitReserve before the context's deadline.
const (
	outcomeRetry          = "retry"
	outcomeGiveUpRetries  = "give_up:retries"
	outcomeGiveUpBody     = "give_up:body"
	outcomeGiveUpBudget   = "give_up:budget"
	outcomeGiveUpDeadline = "give_up:deadline"
)

// rateLimitHeaders are the response headers recorded on a 429, verbatim. They
// are recorded, not obeyed: the wait is always the next minute plus
// rateLimitMargin. The two families tell the limiters apart: the entryway
// answers ratelimit-* with 3000;w=300, a moved PDS x-ratelimit-* with 1200;w=60.
var rateLimitHeaders = []string{
	"retry-after",
	"ratelimit-limit",
	"ratelimit-remaining",
	"ratelimit-reset",
	"ratelimit-policy",
	"x-ratelimit-limit",
	"x-ratelimit-remaining",
	"x-ratelimit-reset",
}

// RateLimitHit describes one HTTP 429 answered to a call through the client.
type RateLimitHit struct {
	// Op is the NSID of the endpoint that answered the 429, e.g.
	// "com.atproto.repo.createRecord". That is usually the call's own, but a
	// 429 on the token refresh indigo makes inside the call is reported as
	// "com.atproto.server.refreshSession", since its limiter is the entryway's.
	Op string
	// Attempt is the 1-based attempt that drew the 429.
	Attempt int
	// Wait is the time to the next wall-clock minute plus rateLimitMargin:
	// slept when Outcome is "retry", the wait that was refused otherwise.
	Wait time.Duration
	// Outcome is "retry", "give_up:retries", "give_up:body", "give_up:budget"
	// or "give_up:deadline".
	Outcome string
	// Headers holds the rate-limit headers of the 429 response, keyed by
	// lowercase name, with the values exactly as the server sent them.
	Headers map[string]string
}

// Details renders the hit for a stats event: "op=<nsid> attempt=<n>
// wait_ms=<n> outcome=<o>" followed by each header in sorted key order as
// key=%q, since the values contain spaces and commas.
func (h RateLimitHit) Details() string {
	var b strings.Builder
	fmt.Fprintf(&b, "op=%s attempt=%d wait_ms=%d outcome=%s", h.Op, h.Attempt, h.Wait.Milliseconds(), h.Outcome)
	for _, k := range sortedKeys(h.Headers) {
		fmt.Fprintf(&b, " %s=%q", k, h.Headers[k])
	}
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// rateLimitObserver is the process-wide observer New copies into each client.
var rateLimitObserver atomic.Pointer[func(RateLimitHit)]

// SetRateLimitObserver installs fn as the observer every client built by New
// afterwards is given; nil removes it. It is process-wide because clients are
// built in several places, and it is copied at New, so a client keeps the
// observer it was built with. fn is called synchronously, once per 429.
func SetRateLimitObserver(fn func(RateLimitHit)) {
	if fn == nil {
		rateLimitObserver.Store(nil)
		return
	}
	rateLimitObserver.Store(&fn)
}

func currentRateLimitObserver() func(RateLimitHit) {
	if p := rateLimitObserver.Load(); p != nil {
		return *p
	}
	return nil
}

// ErrorClass names the kind of failure err is, in the words the grouper's
// attempt classes use: status_429, status_5xx, status_other (any other HTTP
// status), timeout (a deadline or a network timeout), transport (a cancelled
// context or any other network failure) and other. A nil err returns "".
func ErrorClass(err error) string {
	if err == nil {
		return ""
	}
	var apiErr *atclient.APIError
	if errors.As(err, &apiErr) && apiErr != nil && apiErr.StatusCode > 0 {
		switch {
		case apiErr.StatusCode == http.StatusTooManyRequests:
			return "status_429"
		case apiErr.StatusCode >= 500:
			return "status_5xx"
		}
		return "status_other"
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) || errors.As(err, &netErr) {
		return "transport"
	}
	return "other"
}

// untilNextMinute is the time from now to the next wall-clock minute
// boundary. Exactly on a boundary it is a whole minute: that window has just
// begun.
func untilNextMinute(now time.Time) time.Duration {
	return now.Truncate(time.Minute).Add(time.Minute).Sub(now)
}

// sleepCtx waits for d or until ctx is done, returning ctx's error then.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *BlueskyClient) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *BlueskyClient) sleepFor(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return sleepCtx(ctx, d)
}

// xrpc returns the LexClient every generated atproto call on this client goes
// through, so a rate-limit retry applies at one place. attemptTimeout, when
// positive, bounds each attempt on its own; the wait between attempts sits
// outside it.
func (c *BlueskyClient) xrpc(attemptTimeout time.Duration) lexutil.LexClient {
	return rateLimitedXRPC{c: c, attemptTimeout: attemptTimeout}
}

// rateLimitedXRPC retries a call once after an HTTP 429, just past the next
// wall-clock minute. Only an *atclient.APIError with StatusCode 429 is
// retried: a timeout, a transport error or a 5xx may already have committed
// the record, and a retry would post it twice. A 429 is the server refusing
// the request before doing it.
type rateLimitedXRPC struct {
	c              *BlueskyClient
	attemptTimeout time.Duration
}

func (x rateLimitedXRPC) LexDo(ctx context.Context, method string, inputEncoding string, endpoint string, params map[string]any, bodyData any, out any) error {
	c := x.c
	// A reader body that cannot be rewound would go out empty on a retry.
	_, isReader := bodyData.(io.Reader)
	_, isSeeker := bodyData.(io.Seeker)
	oneShotBody := isReader && !isSeeker
	for attempt := 1; ; attempt++ {
		// LexDo hands an io.Reader body straight through and indigo rewinds an
		// io.Seeker only inside GetBody, so without this a retried uploadBlob
		// would send an empty body.
		if s, ok := bodyData.(io.Seeker); ok {
			if _, err := s.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("failed to rewind request body: %w", err)
			}
		}
		api, rec, err := c.attemptClient()
		if err != nil {
			return err
		}
		attemptCtx, cancel := ctx, context.CancelFunc(func() {})
		if x.attemptTimeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, x.attemptTimeout)
		}
		err = api.LexDo(attemptCtx, method, inputEncoding, endpoint, params, bodyData, out)
		cancel()

		var apiErr *atclient.APIError
		if !errors.As(err, &apiErr) || apiErr == nil || apiErr.StatusCode != http.StatusTooManyRequests {
			return err
		}

		wait := untilNextMinute(c.clock()) + rateLimitMargin
		outcome := outcomeRetry
		slept := time.Duration(c.rateLimitSlept.Load())
		deadline, hasDeadline := ctx.Deadline()
		switch {
		case attempt > rateLimitMaxRetries:
			outcome = outcomeGiveUpRetries
		case oneShotBody:
			outcome = outcomeGiveUpBody
		// Load-then-add is not atomic, so two calls waiting at once on one
		// client could overshoot the budget by at most one wait. Accepted:
		// each client is used by one goroutine today, and concurrent waits
		// would overlap in wall-clock time.
		case slept+wait > rateLimitBudget:
			outcome = outcomeGiveUpBudget
		case hasDeadline && time.Until(deadline) < wait+rateLimitReserve:
			outcome = outcomeGiveUpDeadline
		}
		op := endpoint
		if rec.op != "" {
			op = rec.op
		}
		c.reportRateLimit(RateLimitHit{Op: op, Attempt: attempt, Wait: wait, Outcome: outcome, Headers: rec.headers})
		if outcome != outcomeRetry {
			return err
		}
		if err := c.sleepFor(ctx, wait); err != nil {
			return fmt.Errorf("rate-limit wait interrupted after HTTP 429: %w", err)
		}
		c.rateLimitSlept.Add(int64(wait))
	}
}

// attemptClient returns a shallow copy of the client's APIClient for one
// attempt, on a new http.Client whose transport records the rate-limit
// headers of a 429. The base http.Client (http.DefaultClient for an
// unauthenticated client) is only read: it is process-wide and the Jetstream
// consumer uses it. Auth stays the shared *PasswordAuth, so a token refresh
// still lands on the client.
func (c *BlueskyClient) attemptClient() (*atclient.APIClient, *rateLimitRecorder, error) {
	if c.client == nil {
		return nil, nil, fmt.Errorf("client not authenticated")
	}
	base := c.client.Client
	if base == nil {
		base = http.DefaultClient
	}
	rt := base.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	rec := &rateLimitRecorder{base: rt}
	api := *c.client
	api.Client = &http.Client{
		Transport:     rec,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
		Timeout:       base.Timeout,
	}
	return &api, rec, nil
}

// reportRateLimit logs one 429 and hands it to the client's observer.
func (c *BlueskyClient) reportRateLimit(hit RateLimitHit) {
	args := []any{"op", hit.Op, "attempt", hit.Attempt, "wait_ms", hit.Wait.Milliseconds(), "outcome", hit.Outcome}
	for _, k := range sortedKeys(hit.Headers) {
		args = append(args, k, hit.Headers[k])
	}
	slog.Warn("bluesky rate limited", args...)
	if c.onRateLimit != nil {
		c.onRateLimit(hit)
	}
}

// rateLimitRecorder is the per-attempt transport: it passes every request to
// base and, on a 429 response only, copies the rate-limit headers verbatim
// and notes the NSID of the endpoint that answered it, which is not the
// call's own when indigo's token refresh drew the 429. RoundTrip runs on the
// attempt's own goroutine and the fields are read after the attempt returns,
// so no lock is needed.
type rateLimitRecorder struct {
	base    http.RoundTripper
	headers map[string]string
	op      string
}

func (r *rateLimitRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests {
		return resp, err
	}
	h := make(map[string]string)
	for _, name := range rateLimitHeaders {
		if vals := resp.Header.Values(name); len(vals) > 0 {
			h[name] = strings.Join(vals, ", ")
		}
	}
	r.headers = h
	r.op = strings.TrimPrefix(req.URL.Path, "/xrpc/")
	return resp, err
}
