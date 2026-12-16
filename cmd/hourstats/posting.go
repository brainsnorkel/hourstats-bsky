package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/bluesky-social/indigo/api/bsky"
	"github.com/christophergentle/hourstats-bsky/internal/analyzer"
	"github.com/christophergentle/hourstats-bsky/internal/client"
	"github.com/christophergentle/hourstats-bsky/internal/sparkline"
	"github.com/christophergentle/hourstats-bsky/internal/state"
	"github.com/christophergentle/hourstats-bsky/internal/store"
	"github.com/christophergentle/hourstats-bsky/internal/topics"
)

// filterHighConfidence drops sentiment data points whose sample size is below
// minPostsRequired. Low-denominator points produce extreme percentages that
// distort the chart; they are retained in sentiment_history for audit but
// excluded from visualisations and aggregations.
//
// TotalPosts is the analysed population (window minus attempted-and-lost
// posts), so an hour whose hydration hit its deadline keeps its full count
// here and charts like any other; only the post-count rule applies.
func filterHighConfidence(points []store.SentimentDataPoint) []store.SentimentDataPoint {
	filtered := make([]store.SentimentDataPoint, 0, len(points))
	var dropped int
	for _, p := range points {
		if p.TotalPosts < minPostsRequired {
			dropped++
			continue
		}
		filtered = append(filtered, p)
	}
	if dropped > 0 {
		slog.Info("filtered low-confidence sentiment points",
			"dropped", dropped,
			"remaining", len(filtered),
			"min_posts", minPostsRequired,
		)
	}
	return filtered
}

// ---------------------------------------------------------------------------
// Posting helpers
// ---------------------------------------------------------------------------

// summaryPoster is the slice of the Bluesky client that postSummary needs,
// narrowed to one method so the shutdown guard below can be tested.
type summaryPoster interface {
	PostTrendingSummary(ctx context.Context, posts []client.Post, overallSentiment string, analysisIntervalMinutes int, totalPosts int, netSentimentPercentage float64) (string, string, error)
}

// postSummary publishes the cycle summary. quoteControlled marks the #1 post
// as one whose author disabled quoting, which suppresses the quote embed and
// annotates its line instead of rendering as "Removed by author". An empty
// topPosts publishes the aggregate sentiment lines alone, which is what an
// unreachable feature gate costs. The error is the post's own when it failed
// and ctx's when shutdown skipped it, so the caller can tell the two apart.
func postSummary(ctx context.Context, bskyClient summaryPoster, topPosts []analyzer.AnalyzedPost, overallSentiment string, netPct float64, analysisMinutes, totalPosts int, quoteControlled bool) (string, string, error) {
	// A ctx already cancelled by SIGTERM must not publish: the surrounding DB
	// writes fail with "context canceled", so the post would be an orphan with
	// a hole in sentiment_history behind it. PostTrendingSummary honours ctx
	// too, but refusing here stops it before any request is built.
	if err := ctx.Err(); err != nil {
		slog.Warn("shutdown in progress, skipping summary post", "error", err)
		return "", "", err
	}

	clientPosts := make([]client.Post, len(topPosts))
	for i, ap := range topPosts {
		clientPosts[i] = client.Post{
			URI: ap.URI, CID: ap.CID, Text: ap.Text, Author: ap.Author,
			Likes: ap.Likes, Reposts: ap.Reposts, Replies: ap.Replies,
			CreatedAt: ap.CreatedAt, Sentiment: ap.Sentiment, EngagementScore: ap.EngagementScore,
		}
	}
	if quoteControlled && len(clientPosts) > 0 {
		clientPosts[0].QuoteControlled = true
	}

	uri, cid, err := bskyClient.PostTrendingSummary(ctx, clientPosts, overallSentiment, analysisMinutes, totalPosts, netPct)
	if err != nil {
		// A shutdown that lands mid-post (a rate-limit wait, most likely) is
		// not a lost post worth an Error line.
		if ctx.Err() != nil {
			slog.Warn("summary post interrupted by shutdown", "error", err)
			return "", "", err
		}
		slog.Error("post summary failed", "error", err)
		return "", "", err
	}
	slog.Info("summary posted", "uri", uri)
	return uri, cid, nil
}

// ---------------------------------------------------------------------------
// Sparkline
// ---------------------------------------------------------------------------

// sparklinePoster is the slice of the Bluesky client postSparkline needs, so
// its reply and fallback paths can be driven by a fake.
type sparklinePoster interface {
	PostWithImage(ctx context.Context, text string, imageData []byte, altText string, facets ...[]*bsky.RichtextFacet) (string, string, error)
	PostWithImageAsReply(ctx context.Context, text string, imageData []byte, altText string, rootURI, rootCID, parentURI, parentCID string) (string, string, error)
}

// sparklineResult is how the seven-day chart fared. The zero value means no
// chart and nothing to report: too few points or DRY_RUN.
type sparklineResult struct {
	// URI and CID are the chart's own; empty when no chart went out.
	URI, CID string
	// RootURI and RootCID are the chart's thread root: the summary when the
	// chart went out as its reply, the chart itself when it went out as a root.
	RootURI, RootCID string
	// Standalone is true only when the reply to the summary failed and the
	// fallback then went out as a root.
	Standalone bool
	// Err is set when the chart was lost, whether its history read or its
	// render failed or its post did.
	Err error
}

// postSparkline renders and posts the seven-day chart as a reply to the
// summary, or as a root post when there is no summary to reply to or the
// reply fails. The caller supplies the history so the same points can feed
// the trending post's week extremes.
func postSparkline(ctx context.Context, poster sparklinePoster, statePoints []state.SentimentDataPoint, summaryURI, summaryCID string, dryRun bool) sparklineResult {
	if len(statePoints) < 2 {
		slog.Info("insufficient data for sparkline after low-confidence filter", "points", len(statePoints))
		return sparklineResult{}
	}

	gen := sparkline.NewSparklineGenerator(nil)
	imgData, err := gen.GenerateSentimentSparkline(statePoints)
	if err != nil {
		slog.Error("generate sparkline failed", "error", err)
		return sparklineResult{Err: fmt.Errorf("failed to render sparkline: %w", err)}
	}

	postText := "Seven day Bluesky sentiment"
	altText := generateSparklineAltText(statePoints)

	if dryRun {
		slog.Info("DRY_RUN: would post sparkline", "points", len(statePoints), "image_bytes", len(imgData))
		return sparklineResult{}
	}

	replyFailed := false
	if summaryURI != "" && summaryCID != "" {
		uri, cid, err := poster.PostWithImageAsReply(ctx, postText, imgData, altText, summaryURI, summaryCID, summaryURI, summaryCID)
		if err == nil {
			slog.Info("sparkline posted", "points", len(statePoints))
			return sparklineResult{URI: uri, CID: cid, RootURI: summaryURI, RootCID: summaryCID}
		}
		slog.Warn("sparkline reply failed, posting standalone", "error", err)
		replyFailed = true
	}

	uri, cid, err := poster.PostWithImage(ctx, postText, imgData, altText)
	if err != nil {
		slog.Warn("sparkline fallback post failed", "error", err)
		return sparklineResult{Err: err}
	}
	slog.Info("sparkline posted", "points", len(statePoints))
	return sparklineResult{URI: uri, CID: cid, RootURI: uri, RootCID: cid, Standalone: replyFailed}
}

// trendingTarget is where the trending post goes given how the chart fared:
// a reply under the chart, in the chart's own thread (rooted at the summary
// when the chart replied to it, at the chart when the chart went out as a
// root), with the week high/low footer as the chart's caption. With no chart
// every ref is empty and footer is false: the trending post goes out as a
// root, and the figures would caption nothing.
func trendingTarget(spark sparklineResult) (rootURI, rootCID, parentURI, parentCID string, footer bool) {
	if spark.URI == "" || spark.CID == "" {
		return "", "", "", "", false
	}
	return spark.RootURI, spark.RootCID, spark.URI, spark.CID, true
}

// ---------------------------------------------------------------------------
// Post failures
// ---------------------------------------------------------------------------

// trendingRecorder wraps the TrendingPoster handed to RunTrendingPost and
// notes what it saw, so the cycle can tell a trending post that fell back to a
// root from one that threaded without internal/topics returning more than an
// error.
type trendingRecorder struct {
	topics.TrendingPoster
	replyFailed      bool // a reply was attempted and failed
	standalonePosted bool // a root post went out
}

func (r *trendingRecorder) PostWithFacets(ctx context.Context, text string, facets []*bsky.RichtextFacet) error {
	err := r.TrendingPoster.PostWithFacets(ctx, text, facets)
	if err == nil {
		r.standalonePosted = true
	}
	return err
}

func (r *trendingRecorder) PostWithFacetsAsReply(ctx context.Context, text string, facets []*bsky.RichtextFacet, rootURI, rootCID, parentURI, parentCID string) (string, string, error) {
	uri, cid, err := r.TrendingPoster.PostWithFacetsAsReply(ctx, text, facets, rootURI, rootCID, parentURI, parentCID)
	if err != nil {
		r.replyFailed = true
	}
	return uri, cid, err
}

// outcome is the trending post's post_failed entry given RunTrendingPost's
// error: any error means the post was lost, and a failed reply followed by a
// root post means it went out unthreaded.
func (r *trendingRecorder) outcome(err error) string {
	return postOutcome(err, r.replyFailed && r.standalonePosted)
}

// postOutcome is one hourly post's post_failed entry: the error's class when
// the post was lost, "standalone" when its reply failed and the fallback went
// out as a root, and "" when there is nothing to report.
func postOutcome(err error, standalone bool) string {
	if err != nil {
		return client.ErrorClass(err)
	}
	if standalone {
		return "standalone"
	}
	return ""
}

// postFailedEvent is the details of the cycle's post_failed event, "" for
// none. A shutdown or a memory guard trip writes none: the shutdown is in the
// log and the trip pages through its own event.
func postFailedEvent(shuttingDown, guardTripped bool, runID string, summaryErr error, spark sparklineResult, trendingOutcome string) string {
	if shuttingDown || guardTripped {
		return ""
	}
	return postFailedDetails(runID,
		postOutcome(summaryErr, false),
		postOutcome(spark.Err, spark.Standalone),
		trendingOutcome)
}

// postFailedDetails renders the post_failed event: "run_id=<id>" followed by
// each affected post, in thread order, as <surface>=<outcome>. It returns ""
// when every outcome is empty, which means no event.
func postFailedDetails(runID, summaryOutcome, sparklineOutcome, trendingOutcome string) string {
	var b strings.Builder
	for _, s := range [...]struct{ surface, outcome string }{
		{"summary", summaryOutcome},
		{"sparkline", sparklineOutcome},
		{"trending", trendingOutcome},
	} {
		if s.outcome != "" {
			fmt.Fprintf(&b, " %s=%s", s.surface, s.outcome)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "run_id=" + runID + b.String()
}
