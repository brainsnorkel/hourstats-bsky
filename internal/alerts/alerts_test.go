package alerts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/christophergentle/hourstats-bsky/internal/store"
)

// testThresholds is DefaultThresholds with a known machine size, so the RSS
// condition does not depend on the environment the test runs in.
func testThresholds() Thresholds {
	cfg := DefaultThresholds()
	cfg.TotalMemoryMB = 1000
	return cfg
}

// names returns the condition names in order, which is what the table tests
// assert on; the messages carry numbers and are checked separately.
func names(conds []Condition) []string {
	out := make([]string, len(conds))
	for i, c := range conds {
		out[i] = c.Name
	}
	return out
}

func severityOf(conds []Condition, name string) string {
	for _, c := range conds {
		if c.Name == name {
			return c.Severity
		}
	}
	return ""
}

func TestEvaluate_Conditions(t *testing.T) {
	mb := int64(1024 * 1024)

	tests := []struct {
		name         string
		latest       *store.StatsSnapshot
		previous     *store.StatsSnapshot
		events       []store.StatsEvent
		report       ConsumerReport
		wantNames    []string
		wantSeverity string // severity expected for wantNames[0], when set
	}{
		{
			name:      "quiet snapshot raises nothing",
			latest:    &store.StatsSnapshot{},
			previous:  &store.StatsSnapshot{},
			wantNames: nil,
		},
		{
			name:      "no snapshots at all raises nothing",
			wantNames: nil,
		},
		{
			name:         "dropped posts in two consecutive snapshots",
			latest:       &store.StatsSnapshot{DroppedPosts: 3},
			previous:     &store.StatsSnapshot{DroppedPosts: 1},
			wantNames:    []string{"dropped_posts"},
			wantSeverity: SeverityError,
		},
		{
			name:      "dropped posts in only the latest snapshot is a spike",
			latest:    &store.StatsSnapshot{DroppedPosts: 3},
			previous:  &store.StatsSnapshot{},
			wantNames: nil,
		},
		{
			name:      "dropped posts with no previous snapshot cannot be sustained",
			latest:    &store.StatsSnapshot{DroppedPosts: 3},
			wantNames: nil,
		},
		{
			name:         "capped posts over the threshold but small next to English stored",
			latest:       &store.StatsSnapshot{CappedPosts: defaultCappedPostsPerSnapshot + 1, EnglishPostsStored: 45000},
			wantNames:    []string{"capped_posts"},
			wantSeverity: SeverityInfo,
		},
		{
			name:         "capped posts at a quarter of English stored are a warning",
			latest:       &store.StatsSnapshot{CappedPosts: 12000, EnglishPostsStored: 45000},
			wantNames:    []string{"capped_posts"},
			wantSeverity: SeverityWarn,
		},
		{
			name:      "capped posts at the threshold",
			latest:    &store.StatsSnapshot{CappedPosts: defaultCappedPostsPerSnapshot},
			wantNames: nil,
		},
		{
			name:         "any denied posts are informational",
			latest:       &store.StatsSnapshot{DeniedPosts: 1},
			wantNames:    []string{"denied_posts"},
			wantSeverity: SeverityInfo,
		},
		{
			name:         "denied posts past the threshold but under three times the firehose",
			latest:       &store.StatsSnapshot{DeniedPosts: defaultDeniedPostsWarn + 1, TotalFirehosePosts: 100000},
			wantNames:    []string{"denied_posts"},
			wantSeverity: SeverityInfo,
		},
		{
			name:         "denied posts over three times the firehose are a warning",
			latest:       &store.StatsSnapshot{DeniedPosts: defaultDeniedPostsWarn + 1, TotalFirehosePosts: 50000},
			wantNames:    []string{"denied_posts"},
			wantSeverity: SeverityWarn,
		},
		{
			name:         "stale posts over the threshold but under three times the firehose",
			latest:       &store.StatsSnapshot{StalePosts: defaultStalePostsPerSnapshot + 1, TotalFirehosePosts: 150000},
			wantNames:    []string{"stale_posts"},
			wantSeverity: SeverityInfo,
		},
		{
			name:         "stale posts over three times the firehose are a warning",
			latest:       &store.StatsSnapshot{StalePosts: defaultStalePostsPerSnapshot + 1, TotalFirehosePosts: 50000},
			wantNames:    []string{"stale_posts"},
			wantSeverity: SeverityWarn,
		},
		{
			name:      "stale posts at prod's routine rate",
			latest:    &store.StatsSnapshot{StalePosts: 200000},
			wantNames: nil,
		},
		{
			name:         "oversized posts over the threshold",
			latest:       &store.StatsSnapshot{OversizedPosts: defaultOversizedPosts + 1},
			wantNames:    []string{"oversized_posts"},
			wantSeverity: SeverityWarn,
		},
		{
			name:         "reconnects summed across both snapshots",
			latest:       &store.StatsSnapshot{ReconnectCount: 2},
			previous:     &store.StatsSnapshot{ReconnectCount: 2},
			wantNames:    []string{"consumer_reconnects"},
			wantSeverity: SeverityWarn,
		},
		{
			name:      "reconnects at the threshold",
			latest:    &store.StatsSnapshot{ReconnectCount: 2},
			previous:  &store.StatsSnapshot{ReconnectCount: 1},
			wantNames: nil,
		},
		{
			name:         "reconnects fall back to the live report with no snapshots",
			report:       ConsumerReport{Reconnects: 9},
			wantNames:    []string{"consumer_reconnects"},
			wantSeverity: SeverityWarn,
		},
		{
			name:      "the live report is ignored once a snapshot exists",
			latest:    &store.StatsSnapshot{},
			report:    ConsumerReport{Reconnects: 9},
			wantNames: nil,
		},
		{
			name:         "cycle duration over the threshold on an analysis snapshot",
			latest:       &store.StatsSnapshot{AnalysisRan: 1, CycleDurationMs: (defaultCycleSeconds + 1) * 1000},
			wantNames:    []string{"cycle_duration"},
			wantSeverity: SeverityWarn,
		},
		{
			name:      "cycle duration on a snapshot that saw no cycle",
			latest:    &store.StatsSnapshot{AnalysisRan: 0, CycleDurationMs: (defaultCycleSeconds + 1) * 1000},
			wantNames: nil,
		},
		{
			name:         "rss over the configured share of the machine",
			latest:       &store.StatsSnapshot{RSSBytes: 601 * mb},
			wantNames:    []string{"rss_high"},
			wantSeverity: SeverityWarn,
		},
		{
			name:      "rss at the configured share of the machine",
			latest:    &store.StatsSnapshot{RSSBytes: 600 * mb},
			wantNames: nil,
		},
		{
			name:         "a memory guard trip is an error",
			latest:       &store.StatsSnapshot{},
			events:       []store.StatsEvent{{EventType: "memory_guard_trip", Details: "rss=1400MB"}},
			wantNames:    []string{"memory_guard_trip"},
			wantSeverity: SeverityError,
		},
		{
			name:   "each alerting event type is reported once",
			latest: &store.StatsSnapshot{},
			events: []store.StatsEvent{
				{EventType: "hydration_timeout", Details: "second"},
				{EventType: "hydration_timeout", Details: "first"},
				{EventType: "window_capped"},
				{EventType: "app_start"},
				{EventType: "cycle_memory_tick"},
			},
			wantNames: []string{"window_capped", "hydration_timeout"},
		},
		{
			name:         "a feature gate outage is visible to alerts",
			latest:       &store.StatsSnapshot{},
			events:       []store.StatsEvent{{EventType: "feature_gate_unavailable", Details: "run_id=run-1 candidates=6"}},
			wantNames:    []string{"feature_gate_unavailable"},
			wantSeverity: SeverityWarn,
		},
		{
			name:         "a Gemini grouping failure is a warning",
			latest:       &store.StatsSnapshot{},
			events:       []store.StatsEvent{{EventType: "grouping_failed", Details: "attempts=2 primary=gemini-2.5-pro:timeout:45001ms fallback=gemini-2.5-flash:no_time:0ms"}},
			wantNames:    []string{"grouping_failed"},
			wantSeverity: SeverityWarn,
		},
		{
			name:      "a grouping fallback-model success is not an alert",
			latest:    &store.StatsSnapshot{},
			events:    []store.StatsEvent{{EventType: "grouping_fallback_model"}},
			wantNames: nil,
		},
		{
			// The Sunday preview's own Discord post failed; raising it here is
			// its retry at the next snapshot.
			name:         "a failed weekly report preview is a warning",
			latest:       &store.StatsSnapshot{},
			events:       []store.StatsEvent{{EventType: "weekly_report_preview_failed", Details: `week_start=2026-11-02 flags=1 error="post discord message: discord returned status 500"`}},
			wantNames:    []string{"weekly_report_preview_failed"},
			wantSeverity: SeverityWarn,
		},
		{
			// Monday's post went out without its topic line; the operator
			// hears which label was dropped.
			name:         "a weekly report that dropped its topic line is a warning",
			latest:       &store.StatsSnapshot{},
			events:       []store.StatsEvent{{EventType: "weekly_report_topic_dropped", Details: `week_start=2026-11-02 years=2024 label="2024 US Presidential Election"`}},
			wantNames:    []string{"weekly_report_topic_dropped"},
			wantSeverity: SeverityWarn,
		},
		{
			name:      "events that are not alerting events are ignored",
			latest:    &store.StatsSnapshot{},
			events:    []store.StatsEvent{{EventType: "app_start"}, {EventType: "wal_pressure_checkpoint"}},
			wantNames: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Evaluate(tt.latest, tt.previous, tt.events, tt.report, testThresholds())
			gotNames := names(got)
			if len(gotNames) != len(tt.wantNames) {
				t.Fatalf("conditions = %v, want %v", gotNames, tt.wantNames)
			}
			for i, want := range tt.wantNames {
				if gotNames[i] != want {
					t.Fatalf("conditions = %v, want %v", gotNames, tt.wantNames)
				}
			}
			if tt.wantSeverity != "" {
				if sev := severityOf(got, tt.wantNames[0]); sev != tt.wantSeverity {
					t.Errorf("%s severity = %q, want %q", tt.wantNames[0], sev, tt.wantSeverity)
				}
			}
		})
	}
}

// TestEvaluate_EventMessageCountsAndDetails pins what an operator actually
// reads: how many of the event happened, and the newest one's details.
func TestEvaluate_EventMessageCountsAndDetails(t *testing.T) {
	events := []store.StatsEvent{
		{EventType: "hydration_timeout", Details: "newest"},
		{EventType: "hydration_timeout", Details: "older"},
		{EventType: "hydration_timeout", Details: "oldest"},
	}
	conds := Evaluate(&store.StatsSnapshot{}, nil, events, ConsumerReport{}, testThresholds())
	if len(conds) != 1 {
		t.Fatalf("conditions = %v, want one", names(conds))
	}
	want := "3 hydration_timeout event(s) since the previous snapshot: newest"
	if !strings.HasPrefix(conds[0].Message, want) || len(conds[0].Message) <= len(want) {
		t.Errorf("message = %q, want prefix %q plus a meaning", conds[0].Message, want)
	}
}

// TestEvaluate_StallDetectedIsActionableError: a firehose stall loses the
// hour's counts, so it pages as an error.
func TestEvaluate_StallDetectedIsActionableError(t *testing.T) {
	found := false
	for _, name := range eventOrder {
		if name == "stall_detected" {
			found = true
		}
	}
	if !found {
		t.Fatal("stall_detected missing from eventOrder")
	}
	events := []store.StatsEvent{
		{EventType: "stall_detected", Details: `last_post_age=10m0s connected=false forced_reconnect=false reconnects_since_last_check=7 endpoint=jetstream1.us-east.bsky.network protocol=v2 last_error="dial: websocket: bad handshake" last_error_age=3s`},
		{EventType: "stall_detected", Details: "older"},
	}
	conds := Evaluate(&store.StatsSnapshot{}, nil, events, ConsumerReport{}, testThresholds())
	if len(conds) != 1 || conds[0].Name != "stall_detected" {
		t.Fatalf("conditions = %v, want [stall_detected]", names(conds))
	}
	if conds[0].Severity != SeverityError {
		t.Errorf("severity = %q, want %q", conds[0].Severity, SeverityError)
	}
	if !conds[0].Actionable {
		t.Error("stall_detected is not actionable")
	}
	if want := "2 stall_detected event(s)"; !strings.HasPrefix(conds[0].Message, want) {
		t.Errorf("message = %q, want prefix %q", conds[0].Message, want)
	}
}

func conditionNamed(conds []Condition, name string) (Condition, bool) {
	for _, c := range conds {
		if c.Name == name {
			return c, true
		}
	}
	return Condition{}, false
}

// TestEvaluate_PostingSkippedActionability: a skipped hour pages only when
// nothing else in the window already has.
func TestEvaluate_PostingSkippedActionability(t *testing.T) {
	skip := func(reason string) store.StatsEvent {
		return store.StatsEvent{EventType: "posting_skipped", Details: "run_id=run-20261104-035500 reason=" + reason +
			" window_posts=193985 hydrated=145543 attempted_lost_pct=25.0 ceiling_posts=150000 rate_limited=0"}
	}
	tests := []struct {
		name   string
		events []store.StatsEvent
		want   bool
	}{
		{"hydration shortfall pages", []store.StatsEvent{skip("hydration_shortfall")}, true},
		{"window capped does not double-page", []store.StatsEvent{skip("window_capped"), {EventType: "window_capped"}}, false},
		{"memory guard does not double-page", []store.StatsEvent{skip("memory_guard"), {EventType: "memory_guard_trip"}}, false},
		{"low post count pages alone", []store.StatsEvent{skip("low_post_count")}, true},
		{"low post count with a stall does not", []store.StatsEvent{skip("low_post_count"), {EventType: "stall_detected"}}, false},
		{"any paging skip in the window pages", []store.StatsEvent{skip("window_capped"), skip("hydration_shortfall")}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conds := Evaluate(&store.StatsSnapshot{AnalysisRan: 1, PostingSkipped: 1}, nil, tt.events, ConsumerReport{}, testThresholds())
			n := 0
			for _, c := range conds {
				if c.Name == "posting_skipped" {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("posting_skipped conditions = %d, want 1 (event replaces the snapshot fallback): %v", n, names(conds))
			}
			c, _ := conditionNamed(conds, "posting_skipped")
			if c.Severity != SeverityWarn {
				t.Errorf("severity = %q, want warn", c.Severity)
			}
			if c.Actionable != tt.want {
				t.Errorf("actionable = %v, want %v", c.Actionable, tt.want)
			}
			if !strings.Contains(c.Message, "reason=") {
				t.Errorf("message %q does not carry the event details", c.Message)
			}
		})
	}
}

// TestEvaluate_PostingSkippedSnapshotFallback: the snapshot flag raises the
// condition only on a snapshot that saw a cycle which skipped posting.
func TestEvaluate_PostingSkippedSnapshotFallback(t *testing.T) {
	tests := []struct {
		name   string
		snap   store.StatsSnapshot
		events []store.StatsEvent
		fires  bool
		action bool
	}{
		{"ran and skipped", store.StatsSnapshot{AnalysisRan: 1, PostingSkipped: 1}, nil, true, true},
		{"skipped flag left over from an earlier cycle", store.StatsSnapshot{AnalysisRan: 0, PostingSkipped: 1}, nil, false, false},
		{"ran and posted", store.StatsSnapshot{AnalysisRan: 1, PostingSkipped: 0}, nil, false, false},
		{"capped window already pages", store.StatsSnapshot{AnalysisRan: 1, PostingSkipped: 1}, []store.StatsEvent{{EventType: "window_capped"}}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap := tt.snap
			conds := Evaluate(&snap, nil, tt.events, ConsumerReport{}, testThresholds())
			c, ok := conditionNamed(conds, "posting_skipped")
			if ok != tt.fires {
				t.Fatalf("posting_skipped fired = %v, want %v: %v", ok, tt.fires, names(conds))
			}
			if ok && c.Actionable != tt.action {
				t.Errorf("actionable = %v, want %v", c.Actionable, tt.action)
			}
		})
	}
}

// TestEvaluate_HydrationCeilingProjected: the early warning is a warn that
// does not page; it exists to be read before the timeout.
func TestEvaluate_HydrationCeilingProjected(t *testing.T) {
	events := []store.StatsEvent{{EventType: "hydration_ceiling_projected",
		Details: "run_id=run-20261104-035500 window_posts=193985 ceiling_posts=150000 projected_unhydrated_pct=22.7"}}
	conds := Evaluate(&store.StatsSnapshot{}, nil, events, ConsumerReport{}, testThresholds())
	c, ok := conditionNamed(conds, "hydration_ceiling_projected")
	if !ok || len(conds) != 1 {
		t.Fatalf("conditions = %v, want [hydration_ceiling_projected]", names(conds))
	}
	if c.Severity != SeverityWarn || c.Actionable {
		t.Errorf("severity = %q actionable = %v, want warn and not actionable", c.Severity, c.Actionable)
	}
	if Status(conds) != StatusWarn {
		t.Errorf("status = %q, want warn", Status(conds))
	}
}

// TestEvaluate_ExemplarValidationFailed: unvalidated exemplars are a warn
// that does not page, listed right after grouping_failed.
func TestEvaluate_ExemplarValidationFailed(t *testing.T) {
	events := []store.StatsEvent{
		{EventType: "exemplar_validation_failed", Details: "class=timeout elapsed_ms=20001 picks=3"},
		{EventType: "grouping_failed", Details: "attempts=1 primary=gemini-3.8-flash:timeout:45001ms"},
	}
	conds := Evaluate(&store.StatsSnapshot{}, nil, events, ConsumerReport{}, testThresholds())
	if got := names(conds); len(got) != 2 || got[0] != "grouping_failed" || got[1] != "exemplar_validation_failed" {
		t.Fatalf("conditions = %v, want [grouping_failed exemplar_validation_failed]", got)
	}
	c, _ := conditionNamed(conds, "exemplar_validation_failed")
	if c.Severity != SeverityWarn || c.Actionable {
		t.Errorf("severity = %q actionable = %v, want warn and not actionable", c.Severity, c.Actionable)
	}
	if !strings.Contains(c.Message, "class=timeout elapsed_ms=20001 picks=3") || !strings.Contains(c.Message, "unvalidated") {
		t.Errorf("message = %q, want the details and the meaning", c.Message)
	}
}

// TestEvaluate_PostFailed: a lost or unthreaded hourly post is a warn that
// does not page, listed right after feature_gate_unavailable.
func TestEvaluate_PostFailed(t *testing.T) {
	events := []store.StatsEvent{
		{EventType: "post_failed", Details: "run_id=run-20261216-195500 summary=status_429 sparkline=status_429"},
		{EventType: "feature_gate_unavailable", Details: "run_id=run-20261216-195500 candidates=10"},
	}
	conds := Evaluate(&store.StatsSnapshot{}, nil, events, ConsumerReport{}, testThresholds())
	if got := names(conds); len(got) != 2 || got[0] != "feature_gate_unavailable" || got[1] != "post_failed" {
		t.Fatalf("conditions = %v, want [feature_gate_unavailable post_failed]", got)
	}
	c, _ := conditionNamed(conds, "post_failed")
	if c.Severity != SeverityWarn || c.Actionable {
		t.Errorf("severity = %q actionable = %v, want warn and not actionable", c.Severity, c.Actionable)
	}
	if !strings.Contains(c.Message, "run_id=run-20261216-195500 summary=status_429 sparkline=status_429") || !strings.Contains(c.Message, "rate limit") {
		t.Errorf("message = %q, want the details and the meaning", c.Message)
	}
}

// TestEventMaps_Consistent: every alerting event has a meaning and a place
// in the report order.
func TestEventMaps_Consistent(t *testing.T) {
	inOrder := make(map[string]bool, len(eventOrder))
	for _, name := range eventOrder {
		inOrder[name] = true
	}
	for name := range alertingEvents {
		if !inOrder[name] {
			t.Errorf("%s missing from eventOrder", name)
		}
		if eventMeaning[name] == "" {
			t.Errorf("%s missing from eventMeaning", name)
		}
	}
	for _, name := range eventOrder {
		if _, ok := alertingEvents[name]; !ok {
			t.Errorf("eventOrder entry %s missing from alertingEvents", name)
		}
	}
	for name := range eventMeaning {
		if _, ok := alertingEvents[name]; !ok {
			t.Errorf("eventMeaning entry %s missing from alertingEvents", name)
		}
	}
}

// TestEvaluate_RSSDisabledWithoutAMachineSize covers the case where nothing in
// the environment describes the machine: a percentage of an unknown total is
// not a threshold, so the condition must not fire.
func TestEvaluate_RSSDisabledWithoutAMachineSize(t *testing.T) {
	cfg := testThresholds()
	cfg.TotalMemoryMB = 0
	conds := Evaluate(&store.StatsSnapshot{RSSBytes: 4 << 30}, nil, nil, ConsumerReport{}, cfg)
	if len(conds) != 0 {
		t.Fatalf("conditions = %v, want none", names(conds))
	}
}

func TestStatus(t *testing.T) {
	tests := []struct {
		name  string
		conds []Condition
		want  string
	}{
		{name: "nothing", want: StatusOK},
		{name: "info only", conds: []Condition{{Severity: SeverityInfo}}, want: StatusOK},
		{name: "a warn", conds: []Condition{{Severity: SeverityInfo}, {Severity: SeverityWarn}}, want: StatusWarn},
		{name: "an error wins", conds: []Condition{{Severity: SeverityWarn}, {Severity: SeverityError}}, want: StatusError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Status(tt.conds); got != tt.want {
				t.Errorf("Status = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestThresholdsFromEnv(t *testing.T) {
	t.Setenv("ALERT_CAPPED_POSTS_PER_SNAPSHOT", "7")
	t.Setenv("ALERT_STALE_POSTS_PER_SNAPSHOT", "1")
	t.Setenv("ALERT_RECONNECTS_PER_HOUR", "0")
	t.Setenv("ALERT_CYCLE_SECONDS", "60")
	t.Setenv("ALERT_RSS_PCT", "80")
	t.Setenv("FLY_VM_MEMORY_MB", "2048")
	t.Setenv("MEMORY_GUARD_TOTAL_MB", "512")

	cfg := ThresholdsFromEnv()
	if cfg.CappedPostsPerSnapshot != 7 || cfg.StalePostsPerSnapshot != 1 {
		t.Errorf("drop thresholds = %d/%d, want 7/1", cfg.CappedPostsPerSnapshot, cfg.StalePostsPerSnapshot)
	}
	if cfg.ReconnectsPerHour != 0 {
		t.Errorf("ReconnectsPerHour = %d, want 0 (zero is a valid threshold, not an unset value)", cfg.ReconnectsPerHour)
	}
	if cfg.CycleSeconds != 60 || cfg.RSSPct != 80 {
		t.Errorf("cycle/rss = %d/%d, want 60/80", cfg.CycleSeconds, cfg.RSSPct)
	}
	// FLY_VM_MEMORY_MB wins: it is the one source that follows a resize.
	if cfg.TotalMemoryMB != 2048 {
		t.Errorf("TotalMemoryMB = %d, want 2048", cfg.TotalMemoryMB)
	}
}

func TestThresholdsFromEnvWith_KeepsBaseCycleSeconds(t *testing.T) {
	base := DefaultThresholds()
	base.CycleSeconds = 1800

	t.Setenv("ALERT_CYCLE_SECONDS", "")
	if got := ThresholdsFromEnvWith(base).CycleSeconds; got != 1800 {
		t.Errorf("unset: CycleSeconds = %d, want the base 1800", got)
	}

	t.Setenv("ALERT_CYCLE_SECONDS", "2400")
	if got := ThresholdsFromEnvWith(base).CycleSeconds; got != 2400 {
		t.Errorf("set: CycleSeconds = %d, want 2400", got)
	}

	t.Setenv("ALERT_CYCLE_SECONDS", "soon")
	if got := ThresholdsFromEnvWith(base).CycleSeconds; got != 1800 {
		t.Errorf("garbage: CycleSeconds = %d, want the base 1800", got)
	}
}

func TestThresholdsFromEnv_GarbageFallsBackToDefaults(t *testing.T) {
	t.Setenv("ALERT_CYCLE_SECONDS", "soon")
	t.Setenv("ALERT_RSS_PCT", "-5")
	cfg := ThresholdsFromEnv()
	if cfg.CycleSeconds != defaultCycleSeconds {
		t.Errorf("CycleSeconds = %d, want %d", cfg.CycleSeconds, defaultCycleSeconds)
	}
	if cfg.RSSPct != defaultRSSPct {
		t.Errorf("RSSPct = %d, want %d", cfg.RSSPct, defaultRSSPct)
	}
}

// fakeSource serves the two reads Run makes.
type fakeSource struct {
	snaps     []store.StatsSnapshot
	snapsErr  error
	events    []store.StatsEvent
	eventsErr error

	snapsSince  time.Time
	eventsSince time.Time
}

func (f *fakeSource) GetSnapshotHistory(_ context.Context, since time.Time, _ int) ([]store.StatsSnapshot, error) {
	f.snapsSince = since
	return f.snaps, f.snapsErr
}

func (f *fakeSource) GetEvents(_ context.Context, since time.Time, _ string, _ int) ([]store.StatsEvent, error) {
	f.eventsSince = since
	return f.events, f.eventsErr
}

func TestRun_EvaluatesAndRecords(t *testing.T) {
	previousAt := time.Now().UTC().Add(-30 * time.Minute)
	src := &fakeSource{
		snaps: []store.StatsSnapshot{
			{SnapshotTime: time.Now().UTC(), DroppedPosts: 5},
			{SnapshotTime: previousAt, DroppedPosts: 2},
		},
		events: []store.StatsEvent{{EventType: "window_capped", Details: "kept=40000"}},
	}
	state := NewState()
	n := NewNotifier("staging", "", nil)

	conds := Run(context.Background(), src, ConsumerReport{}, testThresholds(), state, n)
	if got := names(conds); len(got) != 2 || got[0] != "dropped_posts" || got[1] != "window_capped" {
		t.Fatalf("conditions = %v, want [dropped_posts window_capped]", got)
	}
	// Events are read from the previous snapshot's time, which is the window
	// the latest snapshot covers.
	if !src.eventsSince.Equal(previousAt) {
		t.Errorf("events read since %v, want the previous snapshot time %v", src.eventsSince, previousAt)
	}
	status, active := state.Snapshot()
	if status != StatusError {
		t.Errorf("status = %q, want %q", status, StatusError)
	}
	if len(active) != 2 {
		t.Fatalf("active = %v, want two", active)
	}
}

func TestRun_SnapshotReadFailureIsSwallowed(t *testing.T) {
	src := &fakeSource{snapsErr: errors.New("database is locked")}
	state := NewState()
	if conds := Run(context.Background(), src, ConsumerReport{}, testThresholds(), state, NewNotifier("staging", "", nil)); conds != nil {
		t.Fatalf("conditions = %v, want none", names(conds))
	}
	if status, _ := state.Snapshot(); status != StatusOK {
		t.Errorf("status = %q, want %q (a failed read must not latch an alert)", status, StatusOK)
	}
}

func TestRun_EventReadFailureStillEvaluatesSnapshots(t *testing.T) {
	src := &fakeSource{
		snaps: []store.StatsSnapshot{
			{SnapshotTime: time.Now().UTC(), CappedPosts: defaultCappedPostsPerSnapshot + 1},
		},
		eventsErr: errors.New("database is locked"),
	}
	conds := Run(context.Background(), src, ConsumerReport{}, testThresholds(), NewState(), NewNotifier("staging", "", nil))
	if got := names(conds); len(got) != 1 || got[0] != "capped_posts" {
		t.Fatalf("conditions = %v, want [capped_posts]", got)
	}
}

func TestState_SinceIsStableAcrossEvaluationsAndResetsOnRecurrence(t *testing.T) {
	state := NewState()
	first := time.Date(2026, 9, 12, 1, 0, 0, 0, time.UTC)
	cond := Condition{Name: "capped_posts", Severity: SeverityWarn, Message: "6000"}

	state.Set([]Condition{cond}, first)
	state.Set([]Condition{{Name: "capped_posts", Severity: SeverityWarn, Message: "7000"}}, first.Add(30*time.Minute))
	_, active := state.Snapshot()
	if len(active) != 1 || !active[0].Since.Equal(first) {
		t.Fatalf("since = %v, want the first evaluation %v", active, first)
	}
	if active[0].Message != "7000" {
		t.Errorf("message = %q, want the latest evaluation's", active[0].Message)
	}

	// Clearing and recurring restarts the clock: a fresh occurrence is news.
	state.Set(nil, first.Add(time.Hour))
	if status, got := state.Snapshot(); status != StatusOK || len(got) != 0 {
		t.Fatalf("status/active = %q/%v, want ok and empty", status, got)
	}
	again := first.Add(2 * time.Hour)
	state.Set([]Condition{cond}, again)
	_, active = state.Snapshot()
	if len(active) != 1 || !active[0].Since.Equal(again) {
		t.Fatalf("since = %v, want the recurrence %v", active, again)
	}
}

func TestState_NilIsUsable(t *testing.T) {
	var state *State
	state.Set([]Condition{{Name: "x", Severity: SeverityError}}, time.Now())
	status, active := state.Snapshot()
	if status != StatusOK || active != nil {
		t.Errorf("nil state = %q/%v, want ok/nil", status, active)
	}
}

// TestEvaluate_NamesTopAccounts: the three flood conditions exist so an
// operator can act, and acting means knowing which accounts to look at. The
// rate is the count over the window the consumer accumulated it in, which is
// what separates "a busy account" from "a machine".
func TestEvaluate_NamesTopAccounts(t *testing.T) {
	snapshotTime := time.Date(2026, 9, 12, 12, 30, 0, 0, time.UTC)
	report := ConsumerReport{Offenders: Offenders{
		Since: snapshotTime.Add(-30 * time.Minute),
		Stale: []DIDCount{
			{DID: "did:plc:importer", Count: 1200},
			{DID: "did:plc:second", Count: 15},
		},
		Capped: []DIDCount{{DID: "did:plc:loud", Count: 6000}},
		Denied: []DIDCount{{DID: "did:plc:blocked", Count: 300000}},
	}}

	latest := &store.StatsSnapshot{
		SnapshotTime: snapshotTime,
		StalePosts:   defaultStalePostsPerSnapshot + 1,
		CappedPosts:  defaultCappedPostsPerSnapshot + 1,
		DeniedPosts:  defaultDeniedPostsWarn + 1,
		// Small live figures so all three floods rate a warning here.
		EnglishPostsStored: 1000,
		TotalFirehosePosts: 1000,
	}

	conds := Evaluate(latest, nil, nil, report, testThresholds())

	byName := map[string]Condition{}
	for _, c := range conds {
		byName[c.Name] = c
	}

	stale, ok := byName["stale_posts"]
	if !ok {
		t.Fatalf("conditions = %v, want stale_posts", names(conds))
	}
	wantSuffix := "Top: did:plc:importer 1200 (~40/min); did:plc:second 15 (~0/min)"
	if !strings.HasSuffix(stale.Message, wantSuffix) {
		t.Errorf("stale message = %q, want it to end with %q", stale.Message, wantSuffix)
	}
	if len(stale.Accounts) != 2 || stale.Accounts[0].DID != "did:plc:importer" {
		t.Errorf("stale accounts = %+v, want the breakdown carried structurally", stale.Accounts)
	}

	capped := byName["capped_posts"]
	if !strings.HasSuffix(capped.Message, "Top: did:plc:loud 6000 (~200/min)") {
		t.Errorf("capped message = %q", capped.Message)
	}
	denied := byName["denied_posts"]
	if !strings.HasSuffix(denied.Message, "Top: did:plc:blocked 300000 (~10000/min)") {
		t.Errorf("denied message = %q", denied.Message)
	}
	if denied.Severity != SeverityWarn {
		t.Errorf("denied severity = %q, want warn", denied.Severity)
	}
}

// TestEvaluate_NoAccountsLeavesMessageAlone: a consumer that reported nothing
// (a restart between snapshots, or the info-level denylist trickle) must not
// produce a dangling "Top accounts" line.
func TestEvaluate_NoAccountsLeavesMessageAlone(t *testing.T) {
	latest := &store.StatsSnapshot{
		SnapshotTime: time.Date(2026, 9, 12, 12, 30, 0, 0, time.UTC),
		StalePosts:   defaultStalePostsPerSnapshot + 1,
		DeniedPosts:  1,
	}
	for _, c := range Evaluate(latest, nil, nil, ConsumerReport{}, testThresholds()) {
		if strings.Contains(c.Message, accountsPrefix) {
			t.Errorf("%s names accounts with none reported: %q", c.Name, c.Message)
		}
		if c.Accounts != nil {
			t.Errorf("%s accounts = %+v, want nil", c.Name, c.Accounts)
		}
	}
}

// TestOffenderWindowMinutes: the rate divisor is the window the consumer
// actually accumulated in, falling back to the snapshot cadence when it cannot
// be measured — a rate of "per unknown" would be worse than an assumed one.
func TestOffenderWindowMinutes(t *testing.T) {
	snapshotTime := time.Date(2026, 9, 12, 12, 30, 0, 0, time.UTC)
	latest := &store.StatsSnapshot{SnapshotTime: snapshotTime}

	if got := offenderWindowMinutes(snapshotTime.Add(-15*time.Minute), latest); got != 15 {
		t.Errorf("measured window = %v, want 15", got)
	}
	if got := offenderWindowMinutes(time.Time{}, latest); got != defaultOffenderWindowMinutes {
		t.Errorf("zero Since = %v, want the fallback", got)
	}
	if got := offenderWindowMinutes(snapshotTime.Add(time.Minute), latest); got != defaultOffenderWindowMinutes {
		t.Errorf("Since after the snapshot = %v, want the fallback", got)
	}
	if got := offenderWindowMinutes(snapshotTime.Add(-15*time.Minute), nil); got != defaultOffenderWindowMinutes {
		t.Errorf("no snapshot = %v, want the fallback", got)
	}
}

// TestAccountsTextFallbackRate: with no measurable window the rate is computed
// over the snapshot cadence, so 900 posts reads as 30/min rather than +Inf.
func TestAccountsTextFallbackRate(t *testing.T) {
	got := accountsText([]DIDCount{{DID: "did:plc:a", Count: 900}}, 0)
	want := "Top: did:plc:a 900 (~30/min)"
	if got != want {
		t.Errorf("accountsText = %q, want %q", got, want)
	}
	if accountsText(nil, 30) != "" {
		t.Error("accountsText with no accounts should be empty")
	}
}

func TestFloodSeverity(t *testing.T) {
	cases := []struct {
		dropped, live, pct int64
		want               string
	}{
		{6636, 45000, 25, SeverityInfo},    // the bske.social farm: routine
		{12000, 45000, 25, SeverityWarn},   // over a quarter of English stored
		{120000, 50000, 300, SeverityInfo}, // the import loop: 2.4x firehose
		{200000, 50000, 300, SeverityWarn}, // 4x firehose
		{5, 0, 25, SeverityInfo},           // no live figure: never warn
	}
	for _, c := range cases {
		if got := floodSeverity(c.dropped, c.live, c.pct); got != c.want {
			t.Errorf("floodSeverity(%d,%d,%d) = %s, want %s", c.dropped, c.live, c.pct, got, c.want)
		}
	}
}
