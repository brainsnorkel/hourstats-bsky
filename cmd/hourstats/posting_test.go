package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/api/bsky"
	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/christophergentle/hourstats-bsky/internal/analyzer"
	"github.com/christophergentle/hourstats-bsky/internal/client"
	"github.com/christophergentle/hourstats-bsky/internal/state"
	"github.com/christophergentle/hourstats-bsky/internal/topics"
)

// fakeSummaryPoster records whether a publish was attempted, and with what.
type fakeSummaryPoster struct {
	calls atomic.Int64
	err   error
	posts []client.Post
	// during, when set, runs inside the call, before it returns.
	during func()
}

func (f *fakeSummaryPoster) PostTrendingSummary(_ context.Context, posts []client.Post, _ string, _ int, _ int, _ float64) (string, string, error) {
	f.calls.Add(1)
	f.posts = posts
	if f.during != nil {
		f.during()
	}
	if f.err != nil {
		return "", "", f.err
	}
	return "at://did:plc:bot/app.bsky.feed.post/summary", "summarycid", nil
}

func testTopPosts() []analyzer.AnalyzedPost {
	return []analyzer.AnalyzedPost{
		{Post: analyzer.Post{
			URI: "at://did:plc:a/app.bsky.feed.post/1", CID: "cid1",
			Text: "hello", Author: "alice.bsky.social", Likes: 10,
		}},
	}
}

// TestPostSummarySkipsOnCancelledContext is the regression case: before the
// Bluesky client's PostTrendingSummary took a context it built its own
// context.Background(), so without an explicit guard a SIGTERM that lands after
// hydration still published a post whose run and sentiment rows had already
// failed with "context canceled".
func TestPostSummarySkipsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	poster := &fakeSummaryPoster{}
	uri, cid, err := postSummary(ctx, poster, testTopPosts(), "positive", 12.5, 30, 1000, false)

	if got := poster.calls.Load(); got != 0 {
		t.Errorf("PostTrendingSummary called %d times on a cancelled context, want 0", got)
	}
	if uri != "" || cid != "" {
		t.Errorf("postSummary returned (%q, %q), want empty so no run row records an orphan post", uri, cid)
	}
	// The ctx error, not a post error: a shutdown skip is not a lost post.
	if !errors.Is(err, context.Canceled) {
		t.Errorf("postSummary error = %v, want context.Canceled", err)
	}
}

func TestPostSummaryPublishesOnLiveContext(t *testing.T) {
	poster := &fakeSummaryPoster{}
	uri, cid, err := postSummary(context.Background(), poster, testTopPosts(), "positive", 12.5, 30, 1000, false)

	if got := poster.calls.Load(); got != 1 {
		t.Errorf("PostTrendingSummary called %d times, want 1", got)
	}
	if uri == "" || cid == "" {
		t.Errorf("postSummary returned (%q, %q), want the posted URI and CID", uri, cid)
	}
	if err != nil {
		t.Errorf("postSummary error = %v, want nil", err)
	}
}

func TestPostSummaryReportsPostFailure(t *testing.T) {
	buf := captureLogs(t)
	postErr := &atclient.APIError{StatusCode: 429, Name: "RateLimitExceeded"}
	poster := &fakeSummaryPoster{err: fmt.Errorf("failed to post to Bluesky: %w", postErr)}
	uri, cid, err := postSummary(context.Background(), poster, testTopPosts(), "positive", 12.5, 30, 1000, false)

	if !strings.Contains(buf.String(), `"level":"ERROR","msg":"post summary failed"`) {
		t.Errorf("log = %s, want an Error line for a lost post", buf.String())
	}

	if got := poster.calls.Load(); got != 1 {
		t.Errorf("PostTrendingSummary called %d times, want 1", got)
	}
	if uri != "" || cid != "" {
		t.Errorf("postSummary returned (%q, %q) after a failure, want empty", uri, cid)
	}
	if !errors.Is(err, postErr) {
		t.Errorf("postSummary error = %v, want the post's own error", err)
	}
	if got := client.ErrorClass(err); got != "status_429" {
		t.Errorf("ErrorClass(postSummary error) = %q, want status_429", got)
	}
}

// A shutdown that lands while the post is in flight (a rate-limit wait, most
// likely) is a Warn, not an Error: nothing was lost that the shutdown did not
// already account for. The return values are the post's own, as before.
func TestPostSummaryInterruptedByShutdownWarns(t *testing.T) {
	buf := captureLogs(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	postErr := fmt.Errorf("failed to post to Bluesky: %w",
		fmt.Errorf("rate-limit wait interrupted after HTTP 429: %w", context.Canceled))
	poster := &fakeSummaryPoster{err: postErr, during: cancel}

	uri, cid, err := postSummary(ctx, poster, testTopPosts(), "positive", 12.5, 30, 1000, false)

	if got := poster.calls.Load(); got != 1 {
		t.Errorf("PostTrendingSummary called %d times, want 1", got)
	}
	if uri != "" || cid != "" {
		t.Errorf("postSummary returned (%q, %q), want empty", uri, cid)
	}
	if !errors.Is(err, postErr) {
		t.Errorf("postSummary error = %v, want the post's own error", err)
	}
	logs := buf.String()
	if !strings.Contains(logs, `"level":"WARN","msg":"summary post interrupted by shutdown"`) {
		t.Errorf("log = %s, want the shutdown Warn", logs)
	}
	if strings.Contains(logs, "post summary failed") {
		t.Errorf("log = %s, want no Error line for a post a shutdown interrupted", logs)
	}
}

// TestPostSummaryMarksQuoteControlledTopPost checks the flag reaches the
// client post the embed decision is made from, and only that one.
func TestPostSummaryMarksQuoteControlledTopPost(t *testing.T) {
	topPosts := append(testTopPosts(), analyzer.AnalyzedPost{Post: analyzer.Post{
		URI: "at://did:plc:b/app.bsky.feed.post/2", CID: "cid2",
		Text: "world", Author: "bob.bsky.social", Likes: 5,
	}})

	poster := &fakeSummaryPoster{}
	postSummary(context.Background(), poster, topPosts, "positive", 12.5, 30, 1000, true)

	if len(poster.posts) != 2 {
		t.Fatalf("PostTrendingSummary got %d posts, want 2", len(poster.posts))
	}
	if !poster.posts[0].QuoteControlled {
		t.Error("top post should be marked QuoteControlled so the embed is dropped")
	}
	if poster.posts[1].QuoteControlled {
		t.Error("only the top post is checked, so #2 must not be marked")
	}
}

// TestPostSummaryWithNoTopPostsStillPublishes checks the unreachable-gate
// path: gateTopPosts returns no posts, and the aggregate sentiment lines are
// still published, with nothing named, linked or embedded.
func TestPostSummaryWithNoTopPostsStillPublishes(t *testing.T) {
	poster := &fakeSummaryPoster{}
	uri, cid, _ := postSummary(context.Background(), poster, nil, "positive", 12.5, 30, 1000, false)

	if got := poster.calls.Load(); got != 1 {
		t.Fatalf("PostTrendingSummary called %d times, want 1", got)
	}
	if len(poster.posts) != 0 {
		t.Errorf("PostTrendingSummary got %d posts, want none when the gate was unavailable", len(poster.posts))
	}
	if uri == "" || cid == "" {
		t.Errorf("postSummary returned (%q, %q), want the posted URI and CID", uri, cid)
	}
}

func TestPostSummaryLeavesQuoteControlUnsetByDefault(t *testing.T) {
	poster := &fakeSummaryPoster{}
	postSummary(context.Background(), poster, testTopPosts(), "positive", 12.5, 30, 1000, false)

	if len(poster.posts) != 1 {
		t.Fatalf("PostTrendingSummary got %d posts, want 1", len(poster.posts))
	}
	if poster.posts[0].QuoteControlled {
		t.Error("QuoteControlled should stay false when the check found nothing")
	}
}

// TestBlueskyClientSatisfiesSummaryPoster keeps the narrowed interface honest:
// the production client must still be usable at the call site.
func TestBlueskyClientSatisfiesSummaryPoster(t *testing.T) {
	var _ summaryPoster = (*client.BlueskyClient)(nil)
}

const (
	testSummaryURI    = "at://did:plc:bot/app.bsky.feed.post/summary"
	testSummaryCID    = "summarycid"
	testChartReplyURI = "at://did:plc:bot/app.bsky.feed.post/chart-reply"
	testChartReplyCID = "chartreplycid"
	testChartRootURI  = "at://did:plc:bot/app.bsky.feed.post/chart-root"
	testChartRootCID  = "chartrootcid"
)

// fakeSparklinePoster stands in for the client's two image posts: replyErr
// fails the reply to the summary, rootErr the standalone post.
type fakeSparklinePoster struct {
	replyErr, rootErr     error
	replyCalls, rootCalls int
	replyRefs             [4]string // root URI, root CID, parent URI, parent CID of the last reply
}

func (f *fakeSparklinePoster) PostWithImage(_ context.Context, _ string, _ []byte, _ string, _ ...[]*bsky.RichtextFacet) (string, string, error) {
	f.rootCalls++
	if f.rootErr != nil {
		return "", "", f.rootErr
	}
	return testChartRootURI, testChartRootCID, nil
}

func (f *fakeSparklinePoster) PostWithImageAsReply(_ context.Context, _ string, _ []byte, _ string, rootURI, rootCID, parentURI, parentCID string) (string, string, error) {
	f.replyCalls++
	f.replyRefs = [4]string{rootURI, rootCID, parentURI, parentCID}
	if f.replyErr != nil {
		return "", "", f.replyErr
	}
	return testChartReplyURI, testChartReplyCID, nil
}

// testWeekPoints is the smallest history that renders a chart.
func testWeekPoints() []state.SentimentDataPoint {
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	points := make([]state.SentimentDataPoint, 3)
	for i := range points {
		points[i] = state.SentimentDataPoint{
			Timestamp:           base.Add(time.Duration(i) * time.Hour),
			NetSentimentPercent: 8 + float64(i),
			TotalPosts:          5000,
		}
	}
	return points
}

func TestPostSparkline(t *testing.T) {
	replyErr := errors.New("reply rejected")
	rootErr := errors.New("standalone rejected")
	tests := []struct {
		name                   string
		points                 []state.SentimentDataPoint
		summaryURI, summaryCID string
		dryRun                 bool
		replyErr, rootErr      error
		wantReplyCalls         int
		wantRootCalls          int
		want                   sparklineResult
	}{
		{
			name:   "reply ok",
			points: testWeekPoints(), summaryURI: testSummaryURI, summaryCID: testSummaryCID,
			wantReplyCalls: 1,
			want:           sparklineResult{URI: testChartReplyURI, CID: testChartReplyCID, RootURI: testSummaryURI, RootCID: testSummaryCID},
		},
		{
			name:   "reply fails, standalone ok",
			points: testWeekPoints(), summaryURI: testSummaryURI, summaryCID: testSummaryCID,
			replyErr:       replyErr,
			wantReplyCalls: 1, wantRootCalls: 1,
			want: sparklineResult{URI: testChartRootURI, CID: testChartRootCID, RootURI: testChartRootURI, RootCID: testChartRootCID, Standalone: true},
		},
		{
			name:   "reply fails, standalone fails",
			points: testWeekPoints(), summaryURI: testSummaryURI, summaryCID: testSummaryCID,
			replyErr: replyErr, rootErr: rootErr,
			wantReplyCalls: 1, wantRootCalls: 1,
			want: sparklineResult{Err: rootErr},
		},
		{
			name:          "summary missing, standalone ok",
			points:        testWeekPoints(),
			wantRootCalls: 1,
			want:          sparklineResult{URI: testChartRootURI, CID: testChartRootCID, RootURI: testChartRootURI, RootCID: testChartRootCID},
		},
		{
			name:          "summary missing, standalone fails",
			points:        testWeekPoints(),
			rootErr:       rootErr,
			wantRootCalls: 1,
			want:          sparklineResult{Err: rootErr},
		},
		{
			name:   "too few points",
			points: testWeekPoints()[:1], summaryURI: testSummaryURI, summaryCID: testSummaryCID,
		},
		{
			name:   "dry run",
			points: testWeekPoints(), summaryURI: testSummaryURI, summaryCID: testSummaryCID,
			dryRun: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			poster := &fakeSparklinePoster{replyErr: tt.replyErr, rootErr: tt.rootErr}
			got := postSparkline(context.Background(), poster, tt.points, tt.summaryURI, tt.summaryCID, tt.dryRun)

			if poster.replyCalls != tt.wantReplyCalls || poster.rootCalls != tt.wantRootCalls {
				t.Errorf("calls: reply %d, standalone %d; want reply %d, standalone %d",
					poster.replyCalls, poster.rootCalls, tt.wantReplyCalls, tt.wantRootCalls)
			}
			if poster.replyCalls > 0 {
				want := [4]string{tt.summaryURI, tt.summaryCID, tt.summaryURI, tt.summaryCID}
				if poster.replyRefs != want {
					t.Errorf("reply refs = %v, want root and parent both the summary %v", poster.replyRefs, want)
				}
			}
			if !errors.Is(got.Err, tt.want.Err) {
				t.Errorf("Err = %v, want %v", got.Err, tt.want.Err)
			}
			got.Err, tt.want.Err = nil, nil
			if got != tt.want {
				t.Errorf("result = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPostFailedDetails(t *testing.T) {
	const runID = "run-20261216-195500"
	rateLimited := fmt.Errorf("failed to post to Bluesky: %w", &atclient.APIError{StatusCode: 429, Name: "RateLimitExceeded"})
	badRequest := fmt.Errorf("post trending: %w", &atclient.APIError{StatusCode: 400, Name: "InvalidRequest"})
	tests := []struct {
		name            string
		summaryErr      error
		sparkErr        error
		sparkStandalone bool
		trendErr        error
		trendStandalone bool
		want            string
	}{
		{name: "whole thread out", want: ""},
		{
			name:       "summary lost, chart and trending out",
			summaryErr: rateLimited,
			want:       "run_id=run-20261216-195500 summary=status_429",
		},
		{
			name:       "summary and chart lost, trending lost too",
			summaryErr: rateLimited, sparkErr: rateLimited, trendErr: badRequest,
			want: "run_id=run-20261216-195500 summary=status_429 sparkline=status_429 trending=status_other",
		},
		{
			name:            "chart unthreaded",
			sparkStandalone: true,
			want:            "run_id=run-20261216-195500 sparkline=standalone",
		},
		{
			name:            "trending unthreaded",
			trendStandalone: true,
			want:            "run_id=run-20261216-195500 trending=standalone",
		},
		{
			name:     "trending lost to a non-HTTP error",
			trendErr: errors.New("get snapshots: database is locked"),
			want:     "run_id=run-20261216-195500 trending=other",
		},
		{
			name:            "chart unthreaded, trending timed out",
			sparkStandalone: true,
			trendErr:        fmt.Errorf("post trending: %w", context.DeadlineExceeded),
			want:            "run_id=run-20261216-195500 sparkline=standalone trending=timeout",
		},
		{
			name:            "a lost post is reported lost, not standalone",
			sparkErr:        rateLimited,
			sparkStandalone: true,
			want:            "run_id=run-20261216-195500 sparkline=status_429",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := postFailedDetails(runID,
				postOutcome(tt.summaryErr, false),
				postOutcome(tt.sparkErr, tt.sparkStandalone),
				postOutcome(tt.trendErr, tt.trendStandalone))
			if got != tt.want {
				t.Errorf("postFailedDetails = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestTrendingTarget pins the thread shape the hourly change exists for: the
// trending post replies to the chart inside the chart's own thread, and only
// carries the week high/low footer when there is a chart for it to caption.
func TestTrendingTarget(t *testing.T) {
	tests := []struct {
		name                                        string
		spark                                       sparklineResult
		wantRoot, wantRootCID, wantParent, wantPCID string
		wantFooter                                  bool
	}{
		{
			name:     "chart replied to the summary",
			spark:    sparklineResult{URI: testChartReplyURI, CID: testChartReplyCID, RootURI: testSummaryURI, RootCID: testSummaryCID},
			wantRoot: testSummaryURI, wantRootCID: testSummaryCID,
			wantParent: testChartReplyURI, wantPCID: testChartReplyCID,
			wantFooter: true,
		},
		{
			name:     "chart standalone after its reply failed",
			spark:    sparklineResult{URI: testChartRootURI, CID: testChartRootCID, RootURI: testChartRootURI, RootCID: testChartRootCID, Standalone: true},
			wantRoot: testChartRootURI, wantRootCID: testChartRootCID,
			wantParent: testChartRootURI, wantPCID: testChartRootCID,
			wantFooter: true,
		},
		{
			name:     "summary lost, chart went out as a root",
			spark:    sparklineResult{URI: testChartRootURI, CID: testChartRootCID, RootURI: testChartRootURI, RootCID: testChartRootCID},
			wantRoot: testChartRootURI, wantRootCID: testChartRootCID,
			wantParent: testChartRootURI, wantPCID: testChartRootCID,
			wantFooter: true,
		},
		{name: "no chart"},
		{name: "chart lost", spark: sparklineResult{Err: errors.New("standalone rejected")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, rootCID, parent, parentCID, footer := trendingTarget(tt.spark)
			got := [4]string{root, rootCID, parent, parentCID}
			want := [4]string{tt.wantRoot, tt.wantRootCID, tt.wantParent, tt.wantPCID}
			if got != want {
				t.Errorf("refs (root, root CID, parent, parent CID) = %v, want %v", got, want)
			}
			if footer != tt.wantFooter {
				t.Errorf("footer = %v, want %v", footer, tt.wantFooter)
			}
		})
	}
}

func TestPostFailedEvent(t *testing.T) {
	const runID = "run-20261216-195500"
	rateLimited := fmt.Errorf("failed to post to Bluesky: %w", &atclient.APIError{StatusCode: 429, Name: "RateLimitExceeded"})
	standaloneChart := sparklineResult{URI: testChartRootURI, CID: testChartRootCID, RootURI: testChartRootURI, RootCID: testChartRootCID, Standalone: true}
	tests := []struct {
		name                       string
		shuttingDown, guardTripped bool
		summaryErr                 error
		spark                      sparklineResult
		trendingOutcome            string
		want                       string
	}{
		{
			name:         "suppressed on shutdown",
			shuttingDown: true,
			summaryErr:   rateLimited, spark: standaloneChart, trendingOutcome: "transport",
		},
		{
			name:         "suppressed on a memory guard trip",
			guardTripped: true,
			summaryErr:   rateLimited, spark: standaloneChart,
		},
		{
			name:  "nothing failed",
			spark: sparklineResult{URI: testChartReplyURI, CID: testChartReplyCID, RootURI: testSummaryURI, RootCID: testSummaryCID},
		},
		{
			name:       "summary lost, chart standalone",
			summaryErr: rateLimited, spark: standaloneChart,
			want: "run_id=run-20261216-195500 summary=status_429 sparkline=standalone",
		},
		// A chart lost before any post was attempted, to a failed history
		// read or render, is still a hole in the thread.
		{
			name:  "chart lost to a history read",
			spark: sparklineResult{Err: fmt.Errorf("failed to read sentiment history: %w", errors.New("database is locked"))},
			want:  "run_id=run-20261216-195500 sparkline=other",
		},
		{
			name:  "chart lost to a render failure",
			spark: sparklineResult{Err: fmt.Errorf("failed to render sparkline: %w", errors.New("invalid canvas size 0x0"))},
			want:  "run_id=run-20261216-195500 sparkline=other",
		},
		{
			name:            "trending unthreaded",
			trendingOutcome: "standalone",
			want:            "run_id=run-20261216-195500 trending=standalone",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := postFailedEvent(tt.shuttingDown, tt.guardTripped, runID, tt.summaryErr, tt.spark, tt.trendingOutcome)
			if got != tt.want {
				t.Errorf("postFailedEvent = %q, want %q", got, tt.want)
			}
		})
	}
}

// fakeTrendingPoster stands in for the client's two text posts: replyErr
// fails the reply to the chart, rootErr the standalone post.
type fakeTrendingPoster struct {
	replyErr, rootErr     error
	replyCalls, rootCalls int
}

func (f *fakeTrendingPoster) PostWithFacets(_ context.Context, _ string, _ []*bsky.RichtextFacet) error {
	f.rootCalls++
	return f.rootErr
}

func (f *fakeTrendingPoster) PostWithFacetsAsReply(_ context.Context, _ string, _ []*bsky.RichtextFacet, _, _, _, _ string) (string, string, error) {
	f.replyCalls++
	if f.replyErr != nil {
		return "", "", f.replyErr
	}
	return "at://did:plc:bot/app.bsky.feed.post/trending", "trendingcid", nil
}

// TestTrendingRecorderOutcome drives the recorder through the real
// RunTrendingPost, so the reply-then-fallback order it observes is the one
// internal/topics actually follows.
func TestTrendingRecorderOutcome(t *testing.T) {
	db := newTestStore(t)
	ctx := context.Background()
	snapshotTime := time.Now().UTC().Format(time.RFC3339)
	if err := db.InsertTopicSnapshot(ctx, snapshotTime, 1, "t1", "Politics", "", 15, "[]", "[]", "", "", false, ""); err != nil {
		t.Fatalf("InsertTopicSnapshot: %v", err)
	}
	topicAnalyzer := topics.NewAnalyzer(db, "", "", "")

	rateLimited := &atclient.APIError{StatusCode: 429, Name: "RateLimitExceeded"}
	tests := []struct {
		name              string
		threaded          bool // the chart went out, so the post is a reply to it
		replyErr, rootErr error
		wantReplyCalls    int
		wantRootCalls     int
		want              string
	}{
		{name: "reply ok", threaded: true, wantReplyCalls: 1, want: ""},
		{name: "reply fails, standalone ok", threaded: true, replyErr: rateLimited, wantReplyCalls: 1, wantRootCalls: 1, want: "standalone"},
		{name: "reply fails, standalone fails", threaded: true, replyErr: rateLimited, rootErr: rateLimited, wantReplyCalls: 1, wantRootCalls: 1, want: "status_429"},
		{name: "standalone only", wantRootCalls: 1, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := &fakeTrendingPoster{replyErr: tt.replyErr, rootErr: tt.rootErr}
			rec := &trendingRecorder{TrendingPoster: inner}
			var rootURI, rootCID, parentURI, parentCID string
			if tt.threaded {
				rootURI, rootCID, parentURI, parentCID = testSummaryURI, testSummaryCID, testChartReplyURI, testChartReplyCID
			}
			err := topicAnalyzer.RunTrendingPost(ctx, rec, false, snapshotTime, rootURI, rootCID, parentURI, parentCID, nil)

			if inner.replyCalls != tt.wantReplyCalls || inner.rootCalls != tt.wantRootCalls {
				t.Errorf("calls: reply %d, standalone %d; want reply %d, standalone %d",
					inner.replyCalls, inner.rootCalls, tt.wantReplyCalls, tt.wantRootCalls)
			}
			if got := rec.outcome(err); got != tt.want {
				t.Errorf("outcome = %q (RunTrendingPost error %v), want %q", got, err, tt.want)
			}
		})
	}
}

// TestBlueskyClientSatisfiesPosters keeps the narrowed interfaces honest.
func TestBlueskyClientSatisfiesPosters(t *testing.T) {
	var _ sparklinePoster = (*client.BlueskyClient)(nil)
	var _ topics.TrendingPoster = (*trendingRecorder)(nil)
}
