package reference

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/sempeters/i18n/benchmark/memory"
)

// loadWindow collects PERF-004 load-phase memory samples at the P0-006
// one-second policy slots for exactly the leg's work window: sampling starts at
// the leg start, one sample per one-second slot (slot k ends at start+k·1s,
// exactly the memory.CollectLoad slot arithmetic), and stops when the leg work
// signals completion. The published Collection carries ExpectedSamples equal
// to the samples actually taken, so the memory package's evaluation validates
// the window as complete, actual-provenance evidence covering the entire work
// window (the method is recorded in ADR-0059; memory.CollectLoad itself
// requires the sample count up front, which a work-sized window cannot know in
// advance).
type loadWindow struct {
	mu      sync.Mutex
	samples []memory.Sample
	err     error
	done    chan struct{}
	finite  chan struct{}
}

// startLoadWindow begins one-second slot sampling at start until stop is
// called; stop returns the completed Collection.
func startLoadWindow(ctx context.Context, reader memory.Reader, boundaries []memory.Boundary, start time.Time) *loadWindow {
	w := &loadWindow{done: make(chan struct{}), finite: make(chan struct{})}
	go w.run(ctx, reader, boundaries, start)
	return w
}

func (w *loadWindow) run(ctx context.Context, reader memory.Reader, boundaries []memory.Boundary, start time.Time) {
	defer close(w.finite)
	for k := 1; ; k++ {
		slot := start.Add(time.Duration(k) * time.Second)
		wait := time.Until(slot)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				w.mu.Lock()
				w.err = ctx.Err()
				w.mu.Unlock()
				return
			case <-w.done:
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		// The slot arrived; prefer a completion signaled at the boundary.
		select {
		case <-w.done:
			return
		default:
		}
		reading, readErr := reader.Read(ctx, boundaries)
		sample := buildSample(reading, readErr, slot, memory.PhaseLoad)
		w.mu.Lock()
		w.samples = append(w.samples, sample)
		w.mu.Unlock()
	}
}

// stop ends the window and returns the completed Collection.
func (w *loadWindow) stop(boundaries []memory.Boundary, start time.Time) memory.Collection {
	close(w.done)
	<-w.finite
	w.mu.Lock()
	defer w.mu.Unlock()
	collection := memory.Collection{
		Phase:             memory.PhaseLoad,
		Provenance:        memory.ProvenanceActual,
		Boundaries:        boundaries,
		IntervalNanos:     int64(time.Second),
		CooldownNanos:     0,
		ExpectedSamples:   len(w.samples),
		StartedAt:         start,
		SamplingStartedAt: start,
		CooldownResets:    0,
		Samples:           w.samples,
	}
	if w.err != nil {
		collection.Error = w.err.Error()
	}
	return collection
}

// buildSample maps one raw reader response onto a memory.Sample with the exact
// policy slot (the same mapping memory.Sampler.takeSampleAt performs).
func buildSample(reading memory.Reading, readErr error, slot time.Time, phase memory.Phase) memory.Sample {
	sample := memory.Sample{
		ScheduledFor: slot.UTC(),
		Phase:        phase,
		Provenance:   memory.ProvenanceActual,
		Components:   make([]memory.ComponentSample, 0, len(reading.Components)),
	}
	if readErr != nil {
		sample.Error = readErr.Error()
	}
	var total uint64
	complete := readErr == nil
	for _, component := range reading.Components {
		raw := memory.ComponentSample{Component: component.Component, CgroupPath: component.CgroupPath}
		if component.Err != nil {
			raw.Error = component.Err.Error()
			complete = false
			if sample.Error == "" {
				sample.Error = component.Err.Error()
			}
		} else {
			value := component.Bytes
			raw.Bytes = &value
			total += value
		}
		sample.Components = append(sample.Components, raw)
	}
	if complete && len(sample.Components) == 2 {
		sample.TotalBytes = &total
	}
	sample.Timestamp = time.Now().UTC()
	return sample
}

// idleAttempt records one idle-collection attempt, including retracted ones,
// so every attempt is published in the leg report (ADR-0059 D-05).
type idleAttempt struct {
	Attempt   int       `json:"attempt"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	Outcome   string    `json:"outcome"` // "published" | "retracted"
	Reason    string    `json:"reason,omitempty"`
}

// maxIdleAttempts caps the idle-procedure re-runs. Each attempt is a complete
// normative procedure (30-minute cooldown + 15 one-minute samples); a window
// invalidated by a host wall-clock step or a read error is re-run from a fresh
// cooldown rather than certified, per the memory package's own policy
// (CollectIdle documentation: broken windows must be re-run, never certified).
// The normative procedure and the PERF-004 targets are untouched.
const maxIdleAttempts = 3

// collectIdle runs the PERF-004 idle procedure with the real clock, retrying
// invalidated windows. It returns the published collection plus the full
// attempt history (published and retracted) for honest reporting.
func collectIdle(ctx context.Context, applicationPath, databasePath string) (memory.Collection, []idleAttempt, error) {
	var attempts []idleAttempt
	var lastErr error
	for attempt := 1; attempt <= maxIdleAttempts; attempt++ {
		collection, note, err := collectIdleOnce(ctx, applicationPath, databasePath, attempt)
		attempts = append(attempts, note)
		if err == nil {
			return collection, attempts, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return memory.Collection{}, attempts, fmt.Errorf("reference: idle collection produced no valid window after %d attempts: %w", len(attempts), lastErr)
}

// collectIdleOnce runs one complete normative idle procedure under a
// wall-clock-step watchdog and validates the resulting window.
func collectIdleOnce(ctx context.Context, applicationPath, databasePath string, attempt int) (memory.Collection, idleAttempt, error) {
	note := idleAttempt{Attempt: attempt, StartedAt: time.Now().UTC(), Outcome: "retracted"}
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go watchWallClockStep(attemptCtx, cancel)

	sampler, err := memory.NewCgroupSampler(memory.RealClock{}, applicationPath, databasePath)
	if err != nil {
		note.EndedAt = time.Now().UTC()
		note.Reason = "sampler construction: " + err.Error()
		return memory.Collection{}, note, fmt.Errorf("reference: idle sampler: %w", err)
	}
	traffic := make(chan struct{})
	collection, err := sampler.CollectIdle(attemptCtx, traffic)
	close(traffic)
	note.EndedAt = time.Now().UTC()
	if err != nil {
		note.Reason = "collection error: " + err.Error()
		return collection, note, fmt.Errorf("reference: idle memory collection: %w", err)
	}
	if reason := validateIdleWindow(collection); reason != "" {
		note.Reason = reason
		return collection, note, fmt.Errorf("reference: idle window invalid: %s", reason)
	}
	note.Outcome = "published"
	return collection, note, nil
}

// watchWallClockStep cancels the attempt context when the host wall clock
// steps backward. The normative slot arithmetic is wall-clock based, so a
// backward step invalidates every sample scheduled after it (negative sample
// delays); the attempt must be re-run from a fresh cooldown. Round(0) strips
// the monotonic reading so the comparison is pure wall clock.
func watchWallClockStep(ctx context.Context, cancel context.CancelFunc) {
	var previous time.Time
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			now = now.Round(0)
			if !previous.IsZero() && now.Before(previous) {
				cancel()
				return
			}
			previous = now
		}
	}
}

// validateIdleWindow checks the normative idle-window shape on the raw
// collection before it is published: exactly IdleSampleCount samples,
// slot-aligned to SamplingStartedAt, each taken within its one-minute slot
// (0 <= delay < interval — a negative delay means the host wall clock stepped
// backward), with no read errors and complete component values. The production
// memory.EvaluateIdle applies the same rules; this pre-check decides whether
// to re-run the procedure instead of publishing an ineligible window.
func validateIdleWindow(collection memory.Collection) string {
	if len(collection.Samples) != memory.IdleSampleCount {
		return fmt.Sprintf("window has %d samples, want %d", len(collection.Samples), memory.IdleSampleCount)
	}
	for i, sample := range collection.Samples {
		expectedSlot := collection.SamplingStartedAt.Add(time.Duration(i+1) * memory.IdleInterval)
		if !sample.ScheduledFor.Equal(expectedSlot) {
			return fmt.Sprintf("sample %d scheduled for %s, want slot %s", i, sample.ScheduledFor, expectedSlot)
		}
		delay := sample.Timestamp.Sub(sample.ScheduledFor)
		if delay < 0 {
			return fmt.Sprintf("sample %d taken %s before its slot (host wall clock stepped backward during the window)", i, -delay)
		}
		if delay >= memory.IdleInterval {
			return fmt.Sprintf("sample %d taken %s after its slot (outside the one-minute slot)", i, delay)
		}
		if sample.Error != "" {
			return fmt.Sprintf("sample %d carries read error: %s", i, sample.Error)
		}
		if sample.TotalBytes == nil {
			return fmt.Sprintf("sample %d has no total_bytes value", i)
		}
	}
	return ""
}
