package topics

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/christophergentle/hourstats-bsky/internal/store"
)

// mockGate rejects the URIs it is told to and records what it was asked about.
type mockGate struct {
	calls    atomic.Int64
	asked    []string
	rejected map[string]bool
	err      error
}

func (m *mockGate) Check(_ context.Context, surface string, uris []string) (map[string]bool, error) {
	m.calls.Add(1)
	m.asked = append(m.asked, uris...)
	if surface != "exemplar" {
		return nil, errors.New("unexpected surface: " + surface)
	}
	if m.err != nil {
		return nil, m.err
	}
	out := make(map[string]bool, len(uris))
	for _, uri := range uris {
		out[uri] = !m.rejected[uri]
	}
	return out, nil
}

func TestHydrateExemplars_GateRejectedPrimaryPromotesFallback(t *testing.T) {
	cands := validationCandidates()
	s := &mockCandidateStore{
		candidatesFn: func([]string) []store.ExemplarCandidate { return cands },
	}
	g := &mockGate{rejected: map[string]bool{cands[0].URI: true}}
	v := &mockValidator{}

	hydrator := NewExemplarHydrator(s)
	hydrator.SetGate(g)
	hydrator.SetValidator(v)

	topics := []IdentifiedTopic{topicOf("Jordan Binnington",
		[]string{"jordan_binnington", "canada", "hockey"})}

	result, err := hydrator.HydrateExemplars(context.Background(), topics, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result[0].ExemplarHandle != cands[1].Handle {
		t.Errorf("exemplar handle = %q, want the fallback %q", result[0].ExemplarHandle, cands[1].Handle)
	}

	// The whole point of gating before validation: the rejected post's text
	// must never reach Gemini.
	for _, p := range v.received {
		if p.PostText == cands[0].Text {
			t.Error("a gated-out candidate's text was sent to the validator")
		}
	}
	if len(v.received) != len(cands)-1 {
		t.Errorf("validator received %d pairs, want %d", len(v.received), len(cands)-1)
	}
	if got := g.calls.Load(); got != 1 {
		t.Errorf("gate calls = %d, want 1", got)
	}
}

func TestHydrateExemplars_GateRejectsAllLeavesNoExemplar(t *testing.T) {
	cands := validationCandidates()
	reject := make(map[string]bool, len(cands))
	for _, c := range cands {
		reject[c.URI] = true
	}
	s := &mockCandidateStore{
		candidatesFn: func([]string) []store.ExemplarCandidate { return cands },
	}
	v := &mockValidator{}

	var droppedTopic string
	hydrator := NewExemplarHydrator(s)
	hydrator.SetGate(&mockGate{rejected: reject})
	hydrator.SetValidator(v)
	hydrator.SetDroppedHandler(func(topic string, _ int) { droppedTopic = topic })

	topics := []IdentifiedTopic{topicOf("Jordan Binnington",
		[]string{"jordan_binnington", "canada", "hockey"})}

	result, err := hydrator.HydrateExemplars(context.Background(), topics, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result[0].ExemplarURI != "" || result[0].ExemplarHandle != "" {
		t.Errorf("exemplar = %q / %q, want none when every candidate is gated out",
			result[0].ExemplarURI, result[0].ExemplarHandle)
	}
	if droppedTopic != "Jordan Binnington" {
		t.Errorf("dropped handler saw %q, want the topic label", droppedTopic)
	}
	if v.calls.Load() != 0 {
		t.Error("the validator was called with no candidates left")
	}
}

// A failing gate is asked once: the retry policy belongs to the gate's
// implementation (cmd/hourstats' checkFeatureGate), so a retry here would
// stack on top of it.
func TestHydrateExemplars_GateErrorDropsEveryExemplar(t *testing.T) {
	s := &mockCandidateStore{
		candidatesFn: func([]string) []store.ExemplarCandidate { return validationCandidates() },
	}
	g := &mockGate{err: errors.New("appview down")}
	v := &mockValidator{}

	var droppedTopic string
	droppedCalls := 0
	hydrator := NewExemplarHydrator(s)
	hydrator.SetGate(g)
	hydrator.SetValidator(v)
	hydrator.SetDroppedHandler(func(topic string, _ int) {
		droppedTopic = topic
		droppedCalls++
	})

	topics := []IdentifiedTopic{topicOf("Jordan Binnington",
		[]string{"jordan_binnington", "canada", "hockey"})}

	result, err := hydrator.HydrateExemplars(context.Background(), topics, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result[0].ExemplarURI != "" || result[0].ExemplarHandle != "" {
		t.Errorf("exemplar = %q / %q, want none when the gate is unavailable",
			result[0].ExemplarURI, result[0].ExemplarHandle)
	}
	if got := g.calls.Load(); got != 1 {
		t.Errorf("gate calls = %d, want 1 (the gate owns any retry)", got)
	}
	if v.calls.Load() != 0 {
		t.Error("validation ran on candidates the gate could not judge")
	}
	// The gate-unavailable case costs the same exemplar as an all-rejected
	// one, so it must reach the same metric.
	if droppedCalls != 1 || droppedTopic != "Jordan Binnington" {
		t.Errorf("dropped handler fired %d time(s) for %q, want once for the topic label",
			droppedCalls, droppedTopic)
	}
}

// blockingGate holds the caller inside Check until it is released, which is
// the window an orphaned topic goroutine sits in while the next cycle calls
// SetGate.
type blockingGate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingGate) Check(_ context.Context, _ string, uris []string) (map[string]bool, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	out := make(map[string]bool, len(uris))
	for _, uri := range uris {
		out[uri] = true
	}
	return out, nil
}

// TestHydrateExemplars_SetGateDuringHydration is the data race: a cycle whose
// topic goroutine outlived it is still reading h.gate when the next cycle
// installs its own. Run under -race.
func TestHydrateExemplars_SetGateDuringHydration(t *testing.T) {
	s := &mockCandidateStore{
		candidatesFn: func([]string) []store.ExemplarCandidate { return validationCandidates() },
	}
	g := &blockingGate{entered: make(chan struct{}), release: make(chan struct{})}

	hydrator := NewExemplarHydrator(s)
	hydrator.SetGate(g)

	topics := []IdentifiedTopic{topicOf("Jordan Binnington",
		[]string{"jordan_binnington", "canada", "hockey"})}

	done := make(chan []IdentifiedTopic, 1)
	go func() {
		result, err := hydrator.HydrateExemplars(context.Background(), topics, nil)
		if err != nil {
			t.Error(err)
		}
		done <- result
	}()

	<-g.entered
	// The next cycle installs its own gate while this one is still in flight.
	hydrator.SetGate(&mockGate{})
	close(g.release)

	result := <-done
	if result[0].ExemplarHandle == "" {
		t.Error("exemplar handle is empty, want the gate this cycle started with to have decided")
	}
}
