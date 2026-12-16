package topics

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/api/bsky"
	"github.com/christophergentle/hourstats-bsky/internal/store"
)

type mockAnalyzerStore struct {
	tokens     []store.TopicTokenRow
	tokenCount int64
	countErr   error
	snapshots  []store.TopicSnapshotRow
	identities []store.TopicIdentityRow

	insertedSnapshots []store.TopicSnapshotRow
	upsertedIDs       []string
	purgedTokens      bool
	purgedSnapshots   bool
	purgedIdentities  bool
}

func (m *mockAnalyzerStore) GetTopicTokensSince(_ context.Context, _ string) ([]store.TopicTokenRow, error) {
	return m.tokens, nil
}
func (m *mockAnalyzerStore) GetTopicTokensSinceLimit(_ context.Context, _ string, _ int) ([]store.TopicTokenRow, error) {
	return m.tokens, nil
}
func (m *mockAnalyzerStore) CountTopicTokensSince(_ context.Context, _ string) (int64, error) {
	return m.tokenCount, m.countErr
}
func (m *mockAnalyzerStore) PurgeTopicTokens(_ context.Context, _ string) (int64, error) {
	m.purgedTokens = true
	return 0, nil
}
func (m *mockAnalyzerStore) InsertTopicSnapshot(_ context.Context, snapshotTime string, rank int, topicID, label, description string, postCount int, keywordsJSON, synonymsJSON, exemplarURI, exemplarHandle string, isMeme bool, justification string) error {
	m.insertedSnapshots = append(m.insertedSnapshots, store.TopicSnapshotRow{
		SnapshotTime: snapshotTime, Rank: rank, TopicID: topicID,
		Label: label, Description: description, UniqueAuthorCount: postCount,
		Keywords: keywordsJSON, Synonyms: synonymsJSON, ExemplarURI: exemplarURI, ExemplarHandle: exemplarHandle,
		IsMeme: isMeme, Justification: justification,
	})
	return nil
}
func (m *mockAnalyzerStore) GetTopicSnapshotsSince(_ context.Context, _ string) ([]store.TopicSnapshotRow, error) {
	return m.snapshots, nil
}
func (m *mockAnalyzerStore) PurgeTopicSnapshots(_ context.Context, _ string) (int64, error) {
	m.purgedSnapshots = true
	return 0, nil
}
func (m *mockAnalyzerStore) UpdateSnapshotExemplar(_ context.Context, _ int64, _, _ string) error {
	return nil
}
func (m *mockAnalyzerStore) GetRecentTopicIdentities(_ context.Context, _ string) ([]store.TopicIdentityRow, error) {
	return m.identities, nil
}
func (m *mockAnalyzerStore) UpsertTopicIdentity(_ context.Context, topicID, _, _, _, _ string, _ int) error {
	m.upsertedIDs = append(m.upsertedIDs, topicID)
	return nil
}
func (m *mockAnalyzerStore) PurgeTopicIdentities(_ context.Context, _ string) (int64, error) {
	m.purgedIdentities = true
	return 0, nil
}
func (m *mockAnalyzerStore) GetExemplarCandidates(_ context.Context, _ []string, _ string, _ int) ([]store.ExemplarCandidate, error) {
	return nil, nil
}
func (m *mockAnalyzerStore) SetKeyValue(_ context.Context, _, _ string) error {
	return nil
}

func buildTestTokens() []store.TopicTokenRow {
	var rows []store.TopicTokenRow
	for i := 0; i < 50; i++ {
		b, _ := json.Marshal([]string{"trump", "election"})
		rows = append(rows, store.TopicTokenRow{
			PostURI: fmt.Sprintf("at://a/%d", i), Tokens: string(b), CreatedAt: "2026-01-01T00:00:00Z", AuthorDID: fmt.Sprintf("did:plc:a%d", i),
		})
	}
	for i := 0; i < 40; i++ {
		b, _ := json.Marshal([]string{"weather", "rain"})
		rows = append(rows, store.TopicTokenRow{
			PostURI: fmt.Sprintf("at://b/%d", i), Tokens: string(b), CreatedAt: "2026-01-01T00:00:00Z", AuthorDID: fmt.Sprintf("did:plc:b%d", i),
		})
	}
	for i := 0; i < 30; i++ {
		b, _ := json.Marshal([]string{"sports", "football"})
		rows = append(rows, store.TopicTokenRow{
			PostURI: fmt.Sprintf("at://c/%d", i), Tokens: string(b), CreatedAt: "2026-01-01T00:00:00Z", AuthorDID: fmt.Sprintf("did:plc:c%d", i),
		})
	}
	return rows
}

func TestRunAnalysisCycle_Success(t *testing.T) {
	withoutHeadlines(t)
	clusters := []TopicCluster{
		{Label: "US Politics", Description: "Political discussion", Keywords: []string{"trump", "election"}, Synonyms: []string{}},
		{Label: "Weather", Description: "Weather talk", Keywords: []string{"weather", "rain"}, Synonyms: []string{}},
	}
	geminiText, _ := json.Marshal(clusters)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := geminiResponse{
			Candidates: []geminiCandidate{
				{Content: geminiContent{Parts: []geminiPart{{Text: string(geminiText)}}}},
			},
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	tokens := buildTestTokens()
	ms := &mockAnalyzerStore{
		tokens:     tokens,
		tokenCount: int64(len(tokens)),
	}

	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouperWithEndpoint("test-key", srv.URL),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}

	snapshotTime, err := a.RunAnalysisCycle(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(ms.insertedSnapshots) == 0 {
		t.Error("expected snapshots to be inserted")
	}
	if !ms.purgedTokens {
		t.Error("expected tokens to be purged")
	}
	if snapshotTime == "" {
		t.Error("expected a snapshot time for the cycle that just wrote snapshots")
	}
	if got := ms.insertedSnapshots[0].SnapshotTime; got != snapshotTime {
		t.Errorf("returned snapshot time = %q, want the inserted one %q", snapshotTime, got)
	}
}

func TestRunAnalysisCycle_InsufficientCorpus(t *testing.T) {
	withoutHeadlines(t)
	ms := &mockAnalyzerStore{tokenCount: 50}
	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouper("test", "", ""),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}

	snapshotTime, err := a.RunAnalysisCycle(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(ms.insertedSnapshots) != 0 {
		t.Error("expected no snapshots for insufficient corpus")
	}
	if snapshotTime != "" {
		t.Errorf("snapshot time = %q, want empty so no trending post is published", snapshotTime)
	}
}

// TestRunAnalysisCycle_FewEngagedRows pins the corpus gate on the engaged rows
// read, not the unfiltered token count: 150 token rows in the window but only
// 30 with engagement is a quiet skip, not ErrTopicsUnavailable.
func TestRunAnalysisCycle_FewEngagedRows(t *testing.T) {
	withoutHeadlines(t)
	ms := &mockAnalyzerStore{tokens: buildTestTokens()[:30], tokenCount: 150}
	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouper("test", "", ""),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}

	snapshotTime, err := a.RunAnalysisCycle(context.Background())
	if err != nil {
		t.Fatalf("RunAnalysisCycle error = %v, want nil: too few engaged rows is a skip", err)
	}
	if snapshotTime != "" || len(ms.insertedSnapshots) != 0 {
		t.Errorf("snapshot time = %q with %d snapshots, want none", snapshotTime, len(ms.insertedSnapshots))
	}
}

func TestGroupingTotalTimeout(t *testing.T) {
	a := NewAnalyzer(&mockAnalyzerStore{}, "", "", "")
	if got := a.GroupingTotalTimeout(); got != DefaultGroupingTotalTimeout {
		t.Errorf("default GroupingTotalTimeout = %v, want %v", got, DefaultGroupingTotalTimeout)
	}
	a.SetGroupingTotalTimeout(80 * time.Second)
	if got := a.GroupingTotalTimeout(); got != 80*time.Second {
		t.Errorf("GroupingTotalTimeout = %v, want 80s", got)
	}
}

func TestRunTrendingPost_DryRun(t *testing.T) {
	ms := &mockAnalyzerStore{
		snapshots: []store.TopicSnapshotRow{
			{SnapshotTime: "2026-01-01T00:00:00Z", Rank: 1, TopicID: "t1", Label: "Politics", Keywords: "[]", Synonyms: "[]", UniqueAuthorCount: 10},
			{SnapshotTime: "2026-01-01T06:00:00Z", Rank: 1, TopicID: "t1", Label: "Politics", Keywords: "[]", Synonyms: "[]", UniqueAuthorCount: 15},
		},
	}

	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouper("test", "", ""),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}

	err := a.RunTrendingPost(context.Background(), nil, true, "2026-01-01T06:00:00Z", "", "", "", "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunTrendingPost_NoSnapshots(t *testing.T) {
	ms := &mockAnalyzerStore{}
	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouper("test", "", ""),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}

	err := a.RunTrendingPost(context.Background(), nil, false, "2026-01-01T06:00:00Z", "", "", "", "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

type mockPoster struct {
	posted      bool
	postedReply bool
	text        string
	replyText   string // the text of the last reply attempt, failed or not
	replyErr    error
}

func (m *mockPoster) PostWithFacets(_ context.Context, text string, _ []*bsky.RichtextFacet) error {
	m.posted = true
	m.text = text
	return nil
}

func (m *mockPoster) PostWithFacetsAsReply(_ context.Context, text string, _ []*bsky.RichtextFacet, _, _, _, _ string) (string, string, error) {
	m.replyText = text
	if m.replyErr != nil {
		return "", "", m.replyErr
	}
	m.postedReply = true
	m.text = text
	return "at://reply/uri", "replycid", nil
}

func TestRunTrendingPost_Posts(t *testing.T) {
	ms := &mockAnalyzerStore{
		snapshots: []store.TopicSnapshotRow{
			{SnapshotTime: "2026-01-01T00:00:00Z", Rank: 1, TopicID: "t1", Label: "Politics", Keywords: "[]", Synonyms: "[]", UniqueAuthorCount: 10},
			{SnapshotTime: "2026-01-01T06:00:00Z", Rank: 1, TopicID: "t1", Label: "Politics", Keywords: "[]", Synonyms: "[]", UniqueAuthorCount: 15},
		},
	}

	poster := &mockPoster{}
	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouper("test", "", ""),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}

	err := a.RunTrendingPost(context.Background(), poster, false, "2026-01-01T06:00:00Z", "", "", "", "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !poster.posted {
		t.Error("expected post to be published")
	}
}

func TestRunTrendingPost_AsReply(t *testing.T) {
	ms := &mockAnalyzerStore{
		snapshots: []store.TopicSnapshotRow{
			{SnapshotTime: "2026-01-01T00:00:00Z", Rank: 1, TopicID: "t1", Label: "Politics", Keywords: "[]", Synonyms: "[]", UniqueAuthorCount: 10},
			{SnapshotTime: "2026-01-01T06:00:00Z", Rank: 1, TopicID: "t1", Label: "Politics", Keywords: "[]", Synonyms: "[]", UniqueAuthorCount: 15},
		},
	}

	poster := &mockPoster{}
	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouper("test", "", ""),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}

	err := a.RunTrendingPost(context.Background(), poster, false, "2026-01-01T06:00:00Z", "at://root/uri", "rootcid", "at://spark/uri", "sparkcid", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !poster.postedReply {
		t.Error("expected post as reply")
	}
	if poster.posted {
		t.Error("expected reply path, not standalone")
	}
}

func TestRunTrendingPost_ReplyFallback(t *testing.T) {
	ms := &mockAnalyzerStore{
		snapshots: []store.TopicSnapshotRow{
			{SnapshotTime: "2026-01-01T00:00:00Z", Rank: 1, TopicID: "t1", Label: "Politics", Keywords: "[]", Synonyms: "[]", UniqueAuthorCount: 10},
			{SnapshotTime: "2026-01-01T06:00:00Z", Rank: 1, TopicID: "t1", Label: "Politics", Keywords: "[]", Synonyms: "[]", UniqueAuthorCount: 15},
		},
	}

	poster := &mockPoster{replyErr: fmt.Errorf("reply failed")}
	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouper("test", "", ""),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}

	err := a.RunTrendingPost(context.Background(), poster, false, "2026-01-01T06:00:00Z", "at://root/uri", "rootcid", "at://spark/uri", "sparkcid", sampleExtremes())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if poster.postedReply {
		t.Error("expected reply to fail")
	}
	if !poster.posted {
		t.Error("expected fallback to standalone post")
	}
	// The footer is a caption on the chart: the reply under the chart carries
	// it, the root post that replaces the failed reply does not.
	if !strings.Contains(poster.replyText, footerHeader) {
		t.Errorf("reply attempt text has no %q footer: %q", footerHeader, poster.replyText)
	}
	if strings.Contains(poster.text, footerHeader) {
		t.Errorf("standalone fallback text still carries the %q footer: %q", footerHeader, poster.text)
	}
}

func TestConvertFacets(t *testing.T) {
	facets := []Facet{
		{ByteStart: 0, ByteEnd: 9, Type: FacetTag, Value: "trending"},
		{ByteStart: 10, ByteEnd: 30, Type: FacetLink, Value: "https://example.com"},
	}

	bskyFacets := convertFacets(facets)
	if len(bskyFacets) != 2 {
		t.Fatalf("expected 2 bsky facets, got %d", len(bskyFacets))
	}
	if bskyFacets[0].Features[0].RichtextFacet_Tag == nil {
		t.Error("expected tag facet")
	}
	if bskyFacets[1].Features[0].RichtextFacet_Link == nil {
		t.Error("expected link facet")
	}
}

func TestTokenCorpusRange(t *testing.T) {
	rows := func(times ...string) []store.TopicTokenRow {
		out := make([]store.TopicTokenRow, len(times))
		for i, ts := range times {
			out[i] = store.TopicTokenRow{CreatedAt: ts}
		}
		return out
	}
	const (
		t1 = "2026-11-09T07:55:00Z"
		t2 = "2026-11-09T08:10:00Z"
		t3 = "2026-11-09T08:25:00Z"
		t4 = "2026-11-09T08:40:00Z"
	)
	tests := []struct {
		name                         string
		rows                         []store.TopicTokenRow
		wantMin, wantMedian, wantMax string
	}{
		{"empty", nil, "", "", ""},
		{"one row", rows(t1), t1, t1, t1},
		{"two rows", rows(t1, t2), t1, t2, t2},
		{"odd count", rows(t1, t2, t3), t1, t2, t3},
		{"even count", rows(t1, t2, t3, t4), t1, t3, t4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotMin, gotMedian, gotMax := tokenCorpusRange(tc.rows)
			if gotMin != tc.wantMin || gotMedian != tc.wantMedian || gotMax != tc.wantMax {
				t.Errorf("tokenCorpusRange = (%q, %q, %q), want (%q, %q, %q)",
					gotMin, gotMedian, gotMax, tc.wantMin, tc.wantMedian, tc.wantMax)
			}
		})
	}
}

// TestRunAnalysisCycle_CountFailureIsNotFatal: the token count only feeds a
// log line, so a failed count must not cost the hour its topics.
func TestRunAnalysisCycle_CountFailureIsNotFatal(t *testing.T) {
	withoutHeadlines(t)
	srv := httptest.NewServer(geminiMockHandler([]TopicCluster{
		{Label: "Rainy Weather", Description: "d", Keywords: []string{"weather", "rain"}, Justification: "j"},
	}))
	defer srv.Close()

	tokens := buildTestTokens()
	ms := &mockAnalyzerStore{tokens: tokens, countErr: fmt.Errorf("database is locked")}
	a := &Analyzer{
		store:    ms,
		grouper:  NewGrouperWithEndpoint("test-key", srv.URL),
		tracker:  NewTracker(ms),
		hydrator: NewExemplarHydrator(ms),
	}
	if _, err := a.RunAnalysisCycle(context.Background()); err != nil {
		t.Fatalf("RunAnalysisCycle: %v", err)
	}
	if len(ms.insertedSnapshots) == 0 {
		t.Error("expected snapshots despite the failed count")
	}
}
