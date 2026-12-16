package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/api/bsky"
	indigoclient "github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/lex/util"
)

// fakeRateLimitClock is the injected clock and sleep. Sleep records each wait
// and moves the clock on by it, so no test really waits.
type fakeRateLimitClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
	// sleepHadDeadline records, per sleep, whether the context it was handed
	// carried a deadline.
	sleepHadDeadline []bool
}

func (f *fakeRateLimitClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeRateLimitClock) Sleep(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, hasDeadline := ctx.Deadline()
	f.sleeps = append(f.sleeps, d)
	f.sleepHadDeadline = append(f.sleepHadDeadline, hasDeadline)
	f.now = f.now.Add(d)
	return ctx.Err()
}

func (f *fakeRateLimitClock) set(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = now
}

func (f *fakeRateLimitClock) slept() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.sleeps...)
}

// hitRecorder is the per-client observer the tests install, so they never
// touch the process-wide one.
type hitRecorder struct {
	mu   sync.Mutex
	hits []RateLimitHit
}

func (h *hitRecorder) observe(hit RateLimitHit) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hits = append(h.hits, hit)
}

func (h *hitRecorder) all() []RateLimitHit {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]RateLimitHit(nil), h.hits...)
}

func (h *hitRecorder) outcomes() []string {
	var out []string
	for _, hit := range h.all() {
		out = append(out, hit.Outcome)
	}
	return out
}

// newRateLimitTestClient is newTestClient with the fake clock and sleep and a
// recording observer installed.
func newRateLimitTestClient(host string, now time.Time) (*BlueskyClient, *fakeRateLimitClock, *hitRecorder) {
	c := newTestClient(host)
	clk := &fakeRateLimitClock{now: now}
	c.now, c.sleep = clk.Now, clk.Sleep
	hits := &hitRecorder{}
	c.onRateLimit = hits.observe
	return c, clk, hits
}

// limiterHeaders are the rate-limit headers a 429 carries in these tests, both
// families at once, as the server writes them.
var limiterHeaders = map[string]string{
	"Retry-After":           "27",
	"RateLimit-Limit":       "3000",
	"RateLimit-Remaining":   "0",
	"RateLimit-Reset":       "1765915700",
	"RateLimit-Policy":      "3000;w=300",
	"X-RateLimit-Limit":     "1200, 1200;w=60",
	"X-RateLimit-Remaining": "0",
	"X-RateLimit-Reset":     "1765915440",
}

// wantRecordedHeaders is limiterHeaders as the recorder must keep them:
// lowercase names, values untouched.
var wantRecordedHeaders = map[string]string{
	"retry-after":           "27",
	"ratelimit-limit":       "3000",
	"ratelimit-remaining":   "0",
	"ratelimit-reset":       "1765915700",
	"ratelimit-policy":      "3000;w=300",
	"x-ratelimit-limit":     "1200, 1200;w=60",
	"x-ratelimit-remaining": "0",
	"x-ratelimit-reset":     "1765915440",
}

const createRecordOK = `{"uri":"at://did:plc:bot/app.bsky.feed.post/summary","cid":"summarycid"}`

// rateLimitServer answers requests in order with statuses, the last one
// repeating, and records every request body in full. A 429 carries
// limiterHeaders plus a request ID and content type that must not be recorded.
type rateLimitServer struct {
	*httptest.Server
	mu     sync.Mutex
	bodies [][]byte
	paths  []string
	// inFlight, when set, runs inside the handler on every request, while
	// the client is still waiting for the response.
	inFlight func(*http.Request)
}

func newRateLimitServer(t *testing.T, okBody string, statuses ...int) *rateLimitServer {
	t.Helper()
	s := &rateLimitServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		s.mu.Lock()
		n := len(s.bodies)
		s.bodies = append(s.bodies, body)
		s.paths = append(s.paths, r.URL.Path)
		inFlight := s.inFlight
		s.mu.Unlock()
		if inFlight != nil {
			inFlight(r)
		}

		status := statuses[min(n, len(statuses)-1)]
		w.Header().Set("Content-Type", "application/json")
		switch status {
		case http.StatusTooManyRequests:
			for k, v := range limiterHeaders {
				w.Header().Set(k, v)
			}
			w.Header().Set("X-Request-Id", "req-1")
			w.WriteHeader(status)
			fmt.Fprint(w, `{"error":"RateLimitExceeded","message":"Rate Limit Exceeded"}`)
		case http.StatusOK:
			fmt.Fprint(w, okBody)
		default:
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":"Scripted%d","message":"scripted failure"}`, status)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *rateLimitServer) setInFlight(fn func(*http.Request)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight = fn
}

func (s *rateLimitServer) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func (s *rateLimitServer) body(i int) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bodies[i]
}

// testCreateRecord makes one createRecord call through lc and returns its
// error exactly as the generated helper returned it.
func testCreateRecord(ctx context.Context, lc util.LexClient) error {
	_, err := atproto.RepoCreateRecord(ctx, lc, &atproto.RepoCreateRecord_Input{
		Repo:       "hourstats.bsky.social",
		Collection: "app.bsky.feed.post",
		Record:     &util.LexiconTypeDecoder{Val: &bsky.FeedPost{Text: "hello", CreatedAt: "2026-12-16T20:03:33Z"}},
	})
	return err
}

// is429 reports whether err is the server's 429 *APIError itself, not a
// wrapper around it.
func is429(err error) bool {
	apiErr, ok := err.(*indigoclient.APIError)
	return ok && apiErr.StatusCode == http.StatusTooManyRequests && apiErr.Name == "RateLimitExceeded"
}

func TestRateLimitCreateRecordRetriesAfterNextMinute(t *testing.T) {
	srv := newRateLimitServer(t, createRecordOK, http.StatusTooManyRequests, http.StatusOK)
	// 20:03:33.250 is 26.75 s before 20:04:00; the wait adds the 2 s margin.
	c, clk, hits := newRateLimitTestClient(srv.URL, time.Date(2026, 12, 16, 20, 3, 33, 250_000_000, time.UTC))
	const wantWait = 28750 * time.Millisecond

	posts := []Post{{URI: "at://did:plc:aaa/app.bsky.feed.post/111", CID: "c1", Author: "alice.bsky.social"}}
	uri, cid, err := c.PostTrendingSummary(context.Background(), posts, "positive", 60, 1000, 5.0)
	if err != nil {
		t.Fatalf("PostTrendingSummary() error = %v", err)
	}
	if uri != "at://did:plc:bot/app.bsky.feed.post/summary" || cid != "summarycid" {
		t.Errorf("PostTrendingSummary() = (%q, %q), want the URI and CID of the retried post", uri, cid)
	}
	if got := srv.requests(); got != 2 {
		t.Fatalf("server saw %d requests, want 2", got)
	}
	// The JSON body is marshalled again for the retry: it must still carry
	// the whole record.
	var input struct {
		Record map[string]any `json:"record"`
	}
	if err := json.Unmarshal(srv.body(1), &input); err != nil || input.Record["text"] == "" || input.Record["text"] == nil {
		t.Errorf("retried createRecord body = %q (%v), want the record", srv.body(1), err)
	}

	if got := clk.slept(); !reflect.DeepEqual(got, []time.Duration{wantWait}) {
		t.Errorf("sleeps = %v, want exactly [%v]", got, wantWait)
	}
	if got := time.Duration(c.rateLimitSlept.Load()); got != wantWait {
		t.Errorf("sleep total = %v, want %v", got, wantWait)
	}

	got := hits.all()
	if len(got) != 1 {
		t.Fatalf("observer called %d times, want once: %+v", len(got), got)
	}
	want := RateLimitHit{
		Op:      "com.atproto.repo.createRecord",
		Attempt: 1,
		Wait:    wantWait,
		Outcome: "retry",
		Headers: wantRecordedHeaders,
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("observer hit = %+v\nwant %+v", got[0], want)
	}
}

// Without the rewind a retried uploadBlob sends an empty body: LexDo hands the
// reader through and indigo only rewinds it inside GetBody.
func TestRateLimitUploadBlobResendsEveryByte(t *testing.T) {
	data := bytes.Repeat([]byte("hourstats chart "), 4096)
	ok := fmt.Sprintf(`{"blob":{"$type":"blob","ref":{"$link":"bafkreiccldh766hwcnuxnf2wh6jgzepf2nlu2lvcllt63eww5p6chi4ity"},"mimeType":"image/png","size":%d}}`, len(data))
	srv := newRateLimitServer(t, ok, http.StatusTooManyRequests, http.StatusOK)
	c, clk, hits := newRateLimitTestClient(srv.URL, time.Date(2026, 12, 16, 20, 3, 54, 0, time.UTC))

	img, err := c.UploadImage(context.Background(), data, "alt")
	if err != nil {
		t.Fatalf("UploadImage() error = %v", err)
	}
	if img.Image.Size != int64(len(data)) {
		t.Errorf("blob size = %d, want %d", img.Image.Size, len(data))
	}
	if got := srv.requests(); got != 2 {
		t.Fatalf("server saw %d requests, want 2", got)
	}
	for i := 0; i < 2; i++ {
		if got := srv.body(i); !bytes.Equal(got, data) {
			t.Errorf("attempt %d sent %d bytes, want all %d", i+1, len(got), len(data))
		}
	}
	if got := clk.slept(); !reflect.DeepEqual(got, []time.Duration{8 * time.Second}) {
		t.Errorf("sleeps = %v, want [8s]", got)
	}
	if got := hits.all(); len(got) != 1 || got[0].Op != "com.atproto.repo.uploadBlob" {
		t.Errorf("observer hits = %+v, want one for com.atproto.repo.uploadBlob", got)
	}
}

// A reader body that cannot be rewound would go out empty on a retry, so its
// 429 is returned at once.
func TestRateLimitOneShotBodyIsNotRetried(t *testing.T) {
	data := []byte("hourstats chart")
	srv := newRateLimitServer(t, `{}`, http.StatusTooManyRequests, http.StatusOK)
	c, clk, hits := newRateLimitTestClient(srv.URL, time.Date(2020, 1, 1, 0, 0, 30, 0, time.UTC))

	_, err := atproto.RepoUploadBlob(context.Background(), c.xrpc(0), io.MultiReader(bytes.NewReader(data)))

	if !is429(err) {
		t.Errorf("error = %#v, want the 429 *APIError unchanged", err)
	}
	if got := ErrorClass(err); got != "status_429" {
		t.Errorf("ErrorClass(%v) = %q, want status_429", err, got)
	}
	if got := srv.requests(); got != 1 {
		t.Fatalf("server saw %d requests, want exactly 1", got)
	}
	if got := srv.body(0); !bytes.Equal(got, data) {
		t.Errorf("the one attempt sent %q, want %q", got, data)
	}
	if got := clk.slept(); len(got) != 0 {
		t.Errorf("slept %v, want no sleep", got)
	}
	want := []RateLimitHit{{
		Op:      "com.atproto.repo.uploadBlob",
		Attempt: 1,
		Wait:    32 * time.Second,
		Outcome: "give_up:body",
		Headers: wantRecordedHeaders,
	}}
	if got := hits.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("observer hits = %+v\nwant %+v", got, want)
	}
}

func TestRateLimitGiveUp(t *testing.T) {
	// The fake clock is years from the real one: the deadline rule must use
	// the real time left on ctx, so a rule that read the fake clock would see
	// years of room and retry.
	fakeNow := time.Date(2020, 1, 1, 0, 0, 30, 0, time.UTC) // wait = 30 s + 2 s
	cases := []struct {
		name         string
		statuses     []int
		slept        time.Duration
		deadline     time.Duration // from the real now; 0 means no deadline
		wantErr      bool
		wantRequests int
		wantSleeps   int
		wantOutcomes []string
		// wantGiveUpAttempt and wantGiveUpWait are the attempt and the refused
		// wait the give-up hit, the last one, must carry.
		wantGiveUpAttempt int
		wantGiveUpWait    time.Duration
	}{
		{
			name:         "retries spent",
			statuses:     []int{http.StatusTooManyRequests},
			wantErr:      true,
			wantRequests: 2,
			wantSleeps:   1,
			wantOutcomes: []string{"retry", "give_up:retries"},
			// The 32 s sleep moved the clock to 00:01:02, 58 s before the
			// next minute.
			wantGiveUpAttempt: 2,
			wantGiveUpWait:    60 * time.Second,
		},
		{
			name:              "budget spent",
			statuses:          []int{http.StatusTooManyRequests},
			slept:             160 * time.Second, // 160 + 32 > 180
			wantErr:           true,
			wantRequests:      1,
			wantOutcomes:      []string{"give_up:budget"},
			wantGiveUpAttempt: 1,
			wantGiveUpWait:    32 * time.Second,
		},
		{
			name:         "budget exactly reached still retries",
			statuses:     []int{http.StatusTooManyRequests, http.StatusOK},
			slept:        148 * time.Second, // 148 + 32 = 180
			wantRequests: 2,
			wantSleeps:   1,
			wantOutcomes: []string{"retry"},
		},
		{
			name:              "deadline too close",
			statuses:          []int{http.StatusTooManyRequests},
			deadline:          40 * time.Second, // 40 < 32 + 20
			wantErr:           true,
			wantRequests:      1,
			wantOutcomes:      []string{"give_up:deadline"},
			wantGiveUpAttempt: 1,
			wantGiveUpWait:    32 * time.Second,
		},
		{
			name:         "deadline leaves room",
			statuses:     []int{http.StatusTooManyRequests, http.StatusOK},
			deadline:     2 * time.Minute,
			wantRequests: 2,
			wantSleeps:   1,
			wantOutcomes: []string{"retry"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newRateLimitServer(t, createRecordOK, tc.statuses...)
			c, clk, hits := newRateLimitTestClient(srv.URL, fakeNow)
			c.rateLimitSlept.Store(int64(tc.slept))

			ctx := context.Background()
			if tc.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.deadline)
				defer cancel()
			}
			err := testCreateRecord(ctx, c.xrpc(0))

			if tc.wantErr && !is429(err) {
				t.Errorf("error = %#v, want the 429 *APIError unchanged", err)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("error = %v, want the retry to succeed", err)
			}
			if got := srv.requests(); got != tc.wantRequests {
				t.Errorf("server saw %d requests, want %d", got, tc.wantRequests)
			}
			if got := len(clk.slept()); got != tc.wantSleeps {
				t.Errorf("slept %d times, want %d", got, tc.wantSleeps)
			}
			if got := hits.outcomes(); !reflect.DeepEqual(got, tc.wantOutcomes) {
				t.Errorf("observer outcomes = %v, want %v (one per 429)", got, tc.wantOutcomes)
			}
			if tc.wantGiveUpAttempt > 0 {
				all := hits.all()
				if len(all) == 0 {
					t.Fatal("observer saw no hit, want a give-up")
				}
				last := all[len(all)-1]
				if last.Attempt != tc.wantGiveUpAttempt || last.Wait != tc.wantGiveUpWait {
					t.Errorf("give-up hit attempt %d wait %v, want attempt %d and the refused wait %v",
						last.Attempt, last.Wait, tc.wantGiveUpAttempt, tc.wantGiveUpWait)
				}
			}
		})
	}
}

// The budget is the sum of the sleeps on one client, not a window of wall
// time: five calls an hour apart that each slept 32 s leave 20 s, too little
// for a sixth wait of 32 s.
func TestRateLimitBudgetIsASumOfSleeps(t *testing.T) {
	statuses := []int{}
	for i := 0; i < 5; i++ {
		statuses = append(statuses, http.StatusTooManyRequests, http.StatusOK)
	}
	statuses = append(statuses, http.StatusTooManyRequests)
	srv := newRateLimitServer(t, createRecordOK, statuses...)
	start := time.Date(2020, 1, 1, 0, 0, 30, 0, time.UTC)
	c, clk, hits := newRateLimitTestClient(srv.URL, start)

	for i := 0; i < 5; i++ {
		clk.set(start.Add(time.Duration(i) * time.Hour))
		if err := testCreateRecord(context.Background(), c.xrpc(0)); err != nil {
			t.Fatalf("call %d: %v, want the retry to succeed", i+1, err)
		}
	}
	clk.set(start.Add(5 * time.Hour))
	err := testCreateRecord(context.Background(), c.xrpc(0))
	if !is429(err) {
		t.Fatalf("sixth call error = %#v, want the 429 *APIError unchanged", err)
	}
	if got := time.Duration(c.rateLimitSlept.Load()); got != 160*time.Second {
		t.Errorf("sleep total = %v, want 160s", got)
	}
	if got := srv.requests(); got != 11 {
		t.Errorf("server saw %d requests, want 11", got)
	}
	outcomes := hits.outcomes()
	if len(outcomes) != 6 || outcomes[5] != "give_up:budget" {
		t.Errorf("observer outcomes = %v, want five retries then give_up:budget", outcomes)
	}
}

// A zero-value clock and sleep are the real ones, and the real sleep returns
// as soon as ctx is cancelled rather than waiting out the minute.
func TestRateLimitRealSleepReturnsOnCancel(t *testing.T) {
	srv := newRateLimitServer(t, createRecordOK, http.StatusTooManyRequests, http.StatusOK)
	c := newTestClient(srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hits := &hitRecorder{}
	c.onRateLimit = func(hit RateLimitHit) {
		hits.observe(hit)
		// The observer runs just before the sleep starts.
		time.AfterFunc(5*time.Millisecond, cancel)
	}

	start := time.Now()
	err := testCreateRecord(ctx, c.xrpc(0))
	elapsed := time.Since(start)

	// The interrupted wait says what it was doing and keeps its cause, so a
	// caller still sees a shutdown and the post_failed class is transport.
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want it to wrap context.Canceled", err)
	}
	if err == nil || !strings.Contains(err.Error(), "rate-limit wait interrupted after HTTP 429") {
		t.Errorf("error = %v, want it to name the interrupted rate-limit wait", err)
	}
	if got := ErrorClass(err); got != "transport" {
		t.Errorf("ErrorClass(%v) = %q, want transport", err, got)
	}
	if elapsed > 5*time.Second {
		t.Errorf("returned after %v, want promptly after the cancel", elapsed)
	}
	if got := srv.requests(); got != 1 {
		t.Errorf("server saw %d requests, want 1", got)
	}
	if got := hits.all(); len(got) != 1 || got[0].Outcome != "retry" || got[0].Wait <= rateLimitMargin || got[0].Wait > time.Minute+rateLimitMargin {
		t.Errorf("observer hits = %+v, want one retry with a wait in (2s, 62s]", got)
	}
	if got := c.rateLimitSlept.Load(); got != 0 {
		t.Errorf("sleep total = %v, want 0 for a cancelled sleep", time.Duration(got))
	}
}

// Only a 429 is retried. A 400, a 500, a timeout or a transport error may
// follow a committed write, so each makes exactly one request.
func TestRateLimitRetriesOnly429(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			fmt.Fprint(w, `{"error":"Scripted","message":"scripted failure"}`)
		}
	}
	cases := []struct {
		name           string
		serve          http.HandlerFunc
		attemptTimeout time.Duration
		wantClass      string
	}{
		{name: "400", serve: status(http.StatusBadRequest), wantClass: "status_other"},
		{name: "500", serve: status(http.StatusInternalServerError), wantClass: "status_5xx"},
		{
			name: "timeout",
			serve: func(w http.ResponseWriter, r *http.Request) {
				// Held until the client hangs up, so the attempt always
				// times out. The server only notices the hang-up once the
				// request body has been read.
				_, _ = io.ReadAll(r.Body)
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			},
			// Wide enough that a starved runner still gets the request to
			// the handler before the attempt times out.
			attemptTimeout: 500 * time.Millisecond,
			wantClass:      "timeout",
		},
		{
			name: "transport",
			serve: func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				conn.Close()
			},
			wantClass: "transport",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int64
			entered := make(chan struct{})
			var enterOnce sync.Once
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				enterOnce.Do(func() { close(entered) })
				tc.serve(w, r)
			}))
			defer srv.Close()
			c, clk, hits := newRateLimitTestClient(srv.URL, time.Date(2020, 1, 1, 0, 0, 30, 0, time.UTC))

			err := testCreateRecord(context.Background(), c.xrpc(tc.attemptTimeout))
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			// The client can give up before the handler has counted the
			// request; wait for the count to land rather than read it early.
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the request never reached the handler")
			}
			if got := ErrorClass(err); got != tc.wantClass {
				t.Errorf("ErrorClass(%v) = %q, want %q", err, got, tc.wantClass)
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("server saw %d requests, want exactly 1", got)
			}
			if got := clk.slept(); len(got) != 0 {
				t.Errorf("slept %v, want no sleep", got)
			}
			if got := hits.all(); len(got) != 0 {
				t.Errorf("observer called with %+v, want no call", got)
			}
		})
	}
}

// deadlineRecorder is a base transport that notes how long each request had
// before its context's deadline when it was sent.
type deadlineRecorder struct {
	mu        sync.Mutex
	deadlines []time.Time
	remaining []time.Duration
}

func (d *deadlineRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	deadline, ok := req.Context().Deadline()
	d.mu.Lock()
	if ok {
		d.deadlines = append(d.deadlines, deadline)
		d.remaining = append(d.remaining, time.Until(deadline))
	} else {
		d.deadlines = append(d.deadlines, time.Time{})
		d.remaining = append(d.remaining, -1)
	}
	d.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

// The gate's getPosts is retried like a write, each attempt keeping its own
// 15 s timeout and the wait sitting outside it.
func TestRateLimitGateGetPostsRetries(t *testing.T) {
	const uri = "at://did:plc:aaa/app.bsky.feed.post/1"
	body := fmt.Sprintf(`{"posts":[{"uri":%q,"cid":"c1","indexedAt":"2026-01-01T00:00:00Z","author":{"did":"did:plc:aaa","handle":"a.bsky.social"}}]}`, uri)
	srv := newRateLimitServer(t, body, http.StatusTooManyRequests, http.StatusOK)

	g := newTestGate(srv.URL, newFakeVisibility(nil))
	clk := &fakeRateLimitClock{now: time.Date(2020, 1, 1, 0, 0, 30, 0, time.UTC)}
	hits := &hitRecorder{}
	g.client.now, g.client.sleep, g.client.onRateLimit = clk.Now, clk.Sleep, hits.observe
	rt := &deadlineRecorder{}
	g.client.client.Client = &http.Client{Transport: rt}

	verdicts, err := g.Check(context.Background(), "hourly", []string{uri})
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if v := verdicts[uri]; !v.OK || !v.Quotable {
		t.Errorf("verdict = %+v, want a clean pass after the retry", v)
	}
	if got := srv.requests(); got != 2 {
		t.Fatalf("server saw %d requests, want 2", got)
	}
	if got := hits.all(); len(got) != 1 || got[0].Op != "app.bsky.feed.getPosts" || got[0].Outcome != "retry" {
		t.Errorf("observer hits = %+v, want one retry for app.bsky.feed.getPosts", got)
	}

	if got := clk.slept(); !reflect.DeepEqual(got, []time.Duration{32 * time.Second}) {
		t.Errorf("sleeps = %v, want [32s]", got)
	}
	clk.mu.Lock()
	sleepHadDeadline := append([]bool(nil), clk.sleepHadDeadline...)
	clk.mu.Unlock()
	if len(sleepHadDeadline) != 1 || sleepHadDeadline[0] {
		t.Errorf("sleep context had a deadline (%v), want the wait outside the 15 s attempt timeout", sleepHadDeadline)
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.remaining) != 2 {
		t.Fatalf("transport saw %d requests, want 2", len(rt.remaining))
	}
	for i, left := range rt.remaining {
		if left <= 14*time.Second || left > 15*time.Second {
			t.Errorf("attempt %d had %v before its deadline, want its own 15 s timeout", i+1, left)
		}
	}
	if !rt.deadlines[1].After(rt.deadlines[0]) {
		t.Errorf("attempt deadlines %v then %v, want a fresh deadline per attempt", rt.deadlines[0], rt.deadlines[1])
	}
}

func TestUntilNextMinute(t *testing.T) {
	cases := []struct {
		at   time.Time
		want time.Duration
	}{
		// Exactly on the boundary the window has just begun: a whole minute.
		{time.Date(2026, 12, 16, 20, 4, 0, 0, time.UTC), time.Minute},
		{time.Date(2026, 12, 16, 20, 4, 30, 0, time.UTC), 30 * time.Second},
		{time.Date(2026, 12, 16, 20, 4, 59, 999_000_000, time.UTC), time.Millisecond},
	}
	for _, tc := range cases {
		if got := untilNextMinute(tc.at); got != tc.want {
			t.Errorf("untilNextMinute(%s) = %v, want %v", tc.at.Format("15:04:05.000"), got, tc.want)
		}
	}
}

// stubTransport answers every request with resp.
type stubTransport struct{ resp *http.Response }

func (s stubTransport) RoundTrip(*http.Request) (*http.Response, error) { return s.resp, nil }

func TestRateLimitRecorderKeepsOnlyRateLimitHeadersOn429(t *testing.T) {
	header := func() http.Header {
		h := http.Header{}
		for k, v := range limiterHeaders {
			h.Set(k, v)
		}
		h.Set("Content-Type", "application/json")
		h.Set("X-Request-Id", "req-1")
		h.Set("Set-Cookie", "session=secret")
		return h
	}
	const createRecordURL = "http://pds.example/xrpc/com.atproto.repo.createRecord"
	cases := []struct {
		name   string
		url    string
		status int
		header http.Header
		want   map[string]string
		wantOp string
	}{
		{name: "200 records nothing", url: createRecordURL, status: http.StatusOK, header: header()},
		{name: "503 records nothing", url: createRecordURL, status: http.StatusServiceUnavailable, header: header()},
		{
			name: "429 keeps only the rate-limit headers", url: createRecordURL,
			status: http.StatusTooManyRequests, header: header(),
			want: wantRecordedHeaders, wantOp: "com.atproto.repo.createRecord",
		},
		{
			name:   "429 joins a repeated header",
			url:    createRecordURL,
			status: http.StatusTooManyRequests,
			header: http.Header{"X-Ratelimit-Limit": {"1200", "1200;w=60"}},
			want:   map[string]string{"x-ratelimit-limit": "1200, 1200;w=60"},
			wantOp: "com.atproto.repo.createRecord",
		},
		{
			// indigo's token refresh runs on the attempt's transport inside
			// a createRecord call: the 429 is the entryway's, and is named so.
			name:   "429 on the token refresh names the refresh",
			url:    "https://bsky.social/xrpc/com.atproto.server.refreshSession",
			status: http.StatusTooManyRequests,
			header: http.Header{"Ratelimit-Policy": {"3000;w=300"}},
			want:   map[string]string{"ratelimit-policy": "3000;w=300"},
			wantOp: "com.atproto.server.refreshSession",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Header: tc.header, Body: http.NoBody}
			rec := &rateLimitRecorder{base: stubTransport{resp: resp}}
			req := httptest.NewRequest(http.MethodPost, tc.url, nil)

			got, err := rec.RoundTrip(req)
			if err != nil || got != resp {
				t.Fatalf("RoundTrip() = (%v, %v), want the base response unchanged", got, err)
			}
			if !reflect.DeepEqual(rec.headers, tc.want) {
				t.Errorf("recorded headers = %v, want %v", rec.headers, tc.want)
			}
			if rec.op != tc.wantOp {
				t.Errorf("recorded op = %q, want %q", rec.op, tc.wantOp)
			}
		})
	}
}

// A 429 on the token refresh indigo makes inside a createRecord call is
// reported under the refresh's NSID, not createRecord's: its headers are the
// entryway's limiter, and the event exists to tell the limiters apart.
func TestRateLimitReportsTheEndpointThatDrewThe429(t *testing.T) {
	var refreshes atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/xrpc/com.atproto.server.refreshSession" && refreshes.Add(1) == 1:
			w.Header().Set("RateLimit-Policy", "3000;w=300")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":"RateLimitExceeded","message":"Rate Limit Exceeded"}`)
		case r.URL.Path == "/xrpc/com.atproto.server.refreshSession":
			fmt.Fprint(w, `{"accessJwt":"fresh","refreshJwt":"fresh-refresh","did":"did:plc:bot"}`)
		case r.Header.Get("Authorization") == "Bearer fresh":
			fmt.Fprint(w, createRecordOK)
		default:
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"ExpiredToken","message":"Token has expired"}`)
		}
	}))
	t.Cleanup(srv.Close)
	c, clk, hits := newRateLimitTestClient(srv.URL, time.Date(2020, 1, 1, 0, 0, 30, 0, time.UTC))
	c.client.Auth = &indigoclient.PasswordAuth{Session: indigoclient.PasswordSessionData{
		AccessToken: "stale", RefreshToken: "refresh", Host: srv.URL,
	}}

	if err := testCreateRecord(context.Background(), c.xrpc(0)); err != nil {
		t.Fatalf("createRecord error = %v, want the retry to succeed", err)
	}
	want := []RateLimitHit{{
		Op:      "com.atproto.server.refreshSession",
		Attempt: 1,
		Wait:    32 * time.Second,
		Outcome: "retry",
		Headers: map[string]string{"ratelimit-policy": "3000;w=300"},
	}}
	if got := hits.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("observer hits = %+v\nwant %+v", got, want)
	}
	if got := clk.slept(); !reflect.DeepEqual(got, []time.Duration{32 * time.Second}) {
		t.Errorf("sleeps = %v, want [32s]", got)
	}
}

// timeoutError is a net.Error that reports a timeout.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestErrorClass(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"429", &indigoclient.APIError{StatusCode: 429, Name: "RateLimitExceeded"}, "status_429"},
		{"wrapped 429", fmt.Errorf("failed to post to Bluesky: %w", &indigoclient.APIError{StatusCode: 429}), "status_429"},
		{"500", &indigoclient.APIError{StatusCode: 500}, "status_5xx"},
		{"502", &indigoclient.APIError{StatusCode: 502, Name: "UpstreamFailure"}, "status_5xx"},
		{"400", &indigoclient.APIError{StatusCode: 400, Name: "InvalidRequest"}, "status_other"},
		{"401", &indigoclient.APIError{StatusCode: 401, Name: "ExpiredToken"}, "status_other"},
		{"deadline", context.DeadlineExceeded, "timeout"},
		{"wrapped deadline", fmt.Errorf("failed to upload image: %w", context.DeadlineExceeded), "timeout"},
		{"url error with deadline", &url.Error{Op: "Post", URL: "https://bsky.social", Err: context.DeadlineExceeded}, "timeout"},
		{"net timeout", &net.OpError{Op: "read", Net: "tcp", Err: timeoutError{}}, "timeout"},
		{"cancelled", context.Canceled, "transport"},
		{"url error with cancel", &url.Error{Op: "Post", URL: "https://bsky.social", Err: context.Canceled}, "transport"},
		{"connection refused", &url.Error{Op: "Post", URL: "https://bsky.social", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}, "transport"},
		{"dns", &net.DNSError{Err: "no such host", Name: "bsky.social", IsNotFound: true}, "transport"},
		{"eof", &url.Error{Op: "Post", URL: "https://bsky.social", Err: io.EOF}, "transport"},
		// A typed nil satisfies errors.As; reading its StatusCode would panic.
		{"typed nil APIError", error((*indigoclient.APIError)(nil)), "other"},
		{"APIError with no status", &indigoclient.APIError{}, "other"},
		{"dry run", ErrDryRun, "other"},
		{"plain", errors.New("failed to parse profile record as ActorProfile"), "other"},
	}
	for _, tc := range cases {
		if got := ErrorClass(tc.err); got != tc.want {
			t.Errorf("%s: ErrorClass(%v) = %q, want %q", tc.name, tc.err, got, tc.want)
		}
	}
}

// http.DefaultClient is process-wide and the Jetstream consumer uses it, so a
// call through a client built on it must leave it exactly as it was.
func TestRateLimitLeavesDefaultClientUntouched(t *testing.T) {
	srv := newRateLimitServer(t, createRecordOK, http.StatusTooManyRequests, http.StatusOK)
	c, _, hits := newRateLimitTestClient(srv.URL, time.Date(2020, 1, 1, 0, 0, 30, 0, time.UTC))
	if c.client.Client != http.DefaultClient {
		t.Fatal("test client should sit on http.DefaultClient")
	}
	transport, jar, timeout := http.DefaultClient.Transport, http.DefaultClient.Jar, http.DefaultClient.Timeout
	redirectSet := http.DefaultClient.CheckRedirect != nil
	defaultTransport := http.DefaultTransport

	// Checked while each attempt is in flight too: a swap that is restored by
	// a defer before the call returns would pass the checks after it, while
	// the Jetstream consumer dialled through the swapped transport.
	var inFlightChecks atomic.Int64
	srv.setInFlight(func(*http.Request) {
		inFlightChecks.Add(1)
		if http.DefaultClient.Transport != transport {
			t.Errorf("http.DefaultClient.Transport = %v while a request was in flight, want %v", http.DefaultClient.Transport, transport)
		}
		if http.DefaultTransport != defaultTransport {
			t.Error("http.DefaultTransport was replaced while a request was in flight")
		}
	})

	if _, _, err := c.PostWithFacetsRef(context.Background(), "hello", nil); err != nil {
		t.Fatalf("PostWithFacetsRef() error = %v", err)
	}
	if got := inFlightChecks.Load(); got != 2 {
		t.Errorf("in-flight checks ran %d times, want 2 (the 429 and the retry)", got)
	}

	if http.DefaultClient.Transport != transport {
		t.Errorf("http.DefaultClient.Transport = %v, want %v", http.DefaultClient.Transport, transport)
	}
	if http.DefaultClient.Jar != jar || http.DefaultClient.Timeout != timeout || (http.DefaultClient.CheckRedirect != nil) != redirectSet {
		t.Error("http.DefaultClient fields changed")
	}
	if http.DefaultTransport != defaultTransport {
		t.Error("http.DefaultTransport was replaced")
	}
	if c.client.Client != http.DefaultClient {
		t.Error("the client's own APIClient was given a new http.Client")
	}
	// The headers were still recorded, so the attempt ran on a wrapping
	// transport rather than on the default client.
	if got := hits.all(); len(got) != 1 || !reflect.DeepEqual(got[0].Headers, wantRecordedHeaders) {
		t.Errorf("observer hits = %+v, want one with the recorded headers", got)
	}
}

func TestRateLimitHitDetails(t *testing.T) {
	hit := RateLimitHit{
		Op:      "com.atproto.repo.createRecord",
		Attempt: 2,
		Wait:    28750 * time.Millisecond,
		Outcome: "give_up:retries",
		Headers: map[string]string{
			"x-ratelimit-limit": "1200, 1200;w=60",
			"retry-after":       "27",
			"ratelimit-limit":   "3000",
		},
	}
	want := `op=com.atproto.repo.createRecord attempt=2 wait_ms=28750 outcome=give_up:retries ` +
		`ratelimit-limit="3000" retry-after="27" x-ratelimit-limit="1200, 1200;w=60"`
	if got := hit.Details(); got != want {
		t.Errorf("Details() =\n%s\nwant\n%s", got, want)
	}

	bare := RateLimitHit{Op: "app.bsky.feed.getPosts", Attempt: 1, Wait: 2 * time.Second, Outcome: "retry"}
	if got, want := bare.Details(), "op=app.bsky.feed.getPosts attempt=1 wait_ms=2000 outcome=retry"; got != want {
		t.Errorf("Details() with no headers = %q, want %q", got, want)
	}
}

// The process-wide observer is copied into a client at New. This is the one
// test that touches it, and it puts back what was there.
func TestSetRateLimitObserverIsCopiedAtNew(t *testing.T) {
	prev := currentRateLimitObserver()
	t.Cleanup(func() { SetRateLimitObserver(prev) })

	var got []RateLimitHit
	SetRateLimitObserver(func(hit RateLimitHit) { got = append(got, hit) })
	c := New("hourstats.bsky.social", "secret")
	SetRateLimitObserver(nil)

	if c.onRateLimit == nil {
		t.Fatal("New() did not copy the observer")
	}
	c.onRateLimit(RateLimitHit{Op: "com.atproto.repo.createRecord"})
	if len(got) != 1 || got[0].Op != "com.atproto.repo.createRecord" {
		t.Errorf("observer saw %+v, want the hit", got)
	}
	if New("hourstats.bsky.social", "secret").onRateLimit != nil {
		t.Error("a client built after the observer was removed still has one")
	}
}
