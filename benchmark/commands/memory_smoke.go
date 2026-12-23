package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sempeters/i18n/benchmark/memory"
)

type memorySmokeReport struct {
	Backend            string                `json:"backend"`
	Mode               string                `json:"mode"`
	Status             string                `json:"status"`
	Synthetic          bool                  `json:"synthetic"`
	AcceptanceEligible bool                  `json:"acceptance_eligible"`
	PerformanceStatus  string                `json:"performance_status"`
	Clock              string                `json:"clock"`
	LoadCollection     memory.Collection     `json:"load_collection"`
	LoadEvaluation     memory.LoadEvaluation `json:"load_evaluation"`
	IdleCollection     memory.Collection     `json:"idle_collection"`
	IdleEvaluation     memory.IdleEvaluation `json:"idle_evaluation"`
	LoadRawFile        fileEvidence          `json:"load_raw_file"`
	IdleRawFile        fileEvidence          `json:"idle_raw_file"`
	Limitations        []string              `json:"limitations,omitempty"`
}

func runMemorySmoke(ctx context.Context, backend, workDir string) (memorySmokeReport, error) {
	report := memorySmokeReport{
		Backend: backend, Mode: runnerModeSmoke, Synthetic: true,
		AcceptanceEligible: false, PerformanceStatus: "not_measured", Clock: "manual-synthetic",
		Limitations: []string{
			"Memory values come from temporary synthetic files, not application/database cgroups or reference hardware.",
			"A manual clock exercises policy timing without waiting; load and idle evaluations therefore remain not_eligible.",
		},
	}
	root := filepath.Join(workDir, backend+"-memory")
	applicationPath := filepath.Join(root, "application")
	databasePath := filepath.Join(root, "database")
	for path, value := range map[string]string{applicationPath: "268435456\n", databasePath: "536870912\n"} {
		if err := os.MkdirAll(path, 0o750); err != nil {
			return report, err
		}
		if err := os.WriteFile(filepath.Join(path, "memory.current"), []byte(value), 0o600); err != nil {
			return report, err
		}
	}
	boundaries, err := memory.ApplicationDatabaseBoundaries(applicationPath, databasePath)
	if err != nil {
		return report, err
	}
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	loadClock := newCommandManualClock(start)
	loadSampler, err := memory.NewSampler(memory.NewCgroupReader(), loadClock, boundaries, memory.ProvenanceSynthetic)
	if err != nil {
		return report, err
	}
	loadDone := make(chan struct{})
	loadDriver := driveCommandClock(ctx, loadClock, loadDone)
	loadCollection, loadErr := loadSampler.CollectLoad(ctx, 2)
	close(loadDone)
	if driverErr := <-loadDriver; loadErr == nil {
		loadErr = driverErr
	}
	report.LoadCollection = loadCollection
	if loadErr != nil {
		return report, fmt.Errorf("synthetic load collection: %w", loadErr)
	}
	report.LoadEvaluation, err = memory.EvaluateLoad(loadCollection)
	if err != nil {
		return report, err
	}
	report.LoadRawFile, err = writeCollectionEvidence(filepath.Join(root, "load.json"), loadCollection)
	if err != nil {
		return report, err
	}

	idleClock := newCommandManualClock(start)
	idleSampler, err := memory.NewSampler(memory.NewCgroupReader(), idleClock, boundaries, memory.ProvenanceSynthetic)
	if err != nil {
		return report, err
	}
	traffic := make(chan struct{})
	idleDone := make(chan struct{})
	idleDriver := driveCommandClock(ctx, idleClock, idleDone)
	idleCollection, idleErr := idleSampler.CollectIdle(ctx, traffic)
	close(idleDone)
	close(traffic)
	if driverErr := <-idleDriver; idleErr == nil {
		idleErr = driverErr
	}
	report.IdleCollection = idleCollection
	if idleErr != nil {
		return report, fmt.Errorf("synthetic idle collection: %w", idleErr)
	}
	report.IdleEvaluation, err = memory.EvaluateIdle(idleCollection)
	if err != nil {
		return report, err
	}
	report.IdleRawFile, err = writeCollectionEvidence(filepath.Join(root, "idle.json"), idleCollection)
	if err != nil {
		return report, err
	}

	valid := len(loadCollection.Samples) == 2 && len(idleCollection.Samples) == memory.IdleSampleCount &&
		report.LoadEvaluation.P95Bytes != nil && report.LoadEvaluation.P95Rank == 2 &&
		report.IdleEvaluation.MeanBytes != nil &&
		report.LoadEvaluation.Status == memory.StatusNotEligible && report.IdleEvaluation.Status == memory.StatusNotEligible
	report.Status = "invalid"
	if valid {
		report.Status = "valid"
	}
	return report, nil
}

func writeCollectionEvidence(path string, collection memory.Collection) (fileEvidence, error) {
	contents, err := json.MarshalIndent(collection, "", "  ")
	if err != nil {
		return fileEvidence{}, err
	}
	contents = append(contents, '\n')
	if err := writeFilePrivate(path, contents); err != nil {
		return fileEvidence{}, err
	}
	digest := sha256.Sum256(contents)
	return fileEvidence{Path: path, Bytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:])}, nil
}

type commandManualClock struct {
	mu           sync.Mutex
	now          time.Time
	timers       []*commandManualTimer
	timerCreated chan time.Duration
}

type commandManualTimer struct {
	clock    *commandManualClock
	deadline time.Time
	ch       chan time.Time
	stopped  bool
	fired    bool
}

func newCommandManualClock(start time.Time) *commandManualClock {
	return &commandManualClock{now: start, timerCreated: make(chan time.Duration, 128)}
}

func (c *commandManualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *commandManualClock) NewTimer(d time.Duration) memory.Timer {
	c.mu.Lock()
	timer := &commandManualTimer{clock: c, deadline: c.now.Add(d), ch: make(chan time.Time, 1)}
	c.timers = append(c.timers, timer)
	c.mu.Unlock()
	c.timerCreated <- d
	return timer
}

func (c *commandManualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*commandManualTimer
	for _, timer := range c.timers {
		if !timer.stopped && !timer.fired && !timer.deadline.After(c.now) {
			timer.fired = true
			due = append(due, timer)
		}
	}
	c.mu.Unlock()
	for _, timer := range due {
		timer.ch <- timer.deadline
	}
}

func (t *commandManualTimer) C() <-chan time.Time { return t.ch }

func (t *commandManualTimer) Stop() {
	t.clock.mu.Lock()
	t.stopped = true
	t.clock.mu.Unlock()
}

func driveCommandClock(ctx context.Context, clock *commandManualClock, done <-chan struct{}) <-chan error {
	result := make(chan error, 1)
	go func() {
		defer close(result)
		for {
			select {
			case <-ctx.Done():
				result <- ctx.Err()
				return
			case <-done:
				result <- nil
				return
			case d := <-clock.timerCreated:
				clock.Advance(d)
			}
		}
	}()
	return result
}
