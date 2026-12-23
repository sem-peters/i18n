package memory

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// BytesPerGiB uses the binary GiB unit required by PERF-004.
	BytesPerGiB        uint64        = 1 << 30
	LoadP95LimitBytes  uint64        = 3 * BytesPerGiB
	LoadMaxLimitBytes  uint64        = 3*BytesPerGiB + BytesPerGiB/2
	IdleMeanLimitBytes uint64        = BytesPerGiB
	LoadInterval       time.Duration = time.Second
	IdleCooldown       time.Duration = 30 * time.Minute
	IdleInterval       time.Duration = time.Minute
	IdleSampleCount                  = 15
)

// ErrTrafficDuringCollection means the idle sampling window was invalidated by
// traffic. The caller must start a new idle collection after a fresh cooldown.
var ErrTrafficDuringCollection = errors.New("memory: traffic arrived during idle sample collection")

// Collection contains the sampling policy and all raw samples retained by the
// caller. StartedAt is load start or the latest idle-cooldown reset.
// SamplingStartedAt is load start or the actual end of the idle cooldown.
// IntervalNanos and CooldownNanos use explicit units in JSON.
type Collection struct {
	Phase             Phase      `json:"phase"`
	Provenance        Provenance `json:"provenance"`
	Boundaries        []Boundary `json:"boundaries"`
	IntervalNanos     int64      `json:"interval_nanos"`
	CooldownNanos     int64      `json:"cooldown_nanos"`
	ExpectedSamples   int        `json:"expected_samples"`
	StartedAt         time.Time  `json:"started_at"`
	SamplingStartedAt time.Time  `json:"sampling_started_at"`
	CooldownResets    int        `json:"cooldown_resets"`
	Samples           []Sample   `json:"samples"`
	Error             string     `json:"error,omitempty"`
}

// CollectLoad collects count samples at one-second policy slots. The first
// slot ends one second after load start; a count of 3600 therefore covers a
// 60-minute run with slots at +1s through +60m. Reader failures remain as raw
// samples with null totals. Clock/context failures return all samples collected
// so far together with the error.
func (s *Sampler) CollectLoad(ctx context.Context, count int) (Collection, error) {
	if nilInterface(ctx) {
		return Collection{}, fmt.Errorf("memory: context is nil")
	}
	if count <= 0 {
		return Collection{}, fmt.Errorf("memory: load sample count must be positive, got %d", count)
	}
	const maxDuration = time.Duration(1<<63 - 1)
	if uint64(count) > uint64(maxDuration/LoadInterval) {
		return Collection{}, fmt.Errorf("memory: load sample count %d overflows the scheduling duration", count)
	}
	started := s.clock.Now().UTC()
	if started.IsZero() {
		return Collection{}, fmt.Errorf("memory: clock returned a zero load start time")
	}
	collection := Collection{
		Phase:             PhaseLoad,
		Provenance:        s.provenance,
		Boundaries:        s.Boundaries(),
		IntervalNanos:     int64(LoadInterval),
		ExpectedSamples:   count,
		StartedAt:         started,
		SamplingStartedAt: started,
		Samples:           make([]Sample, 0, count),
	}
	for i := 0; i < count; i++ {
		scheduled := started.Add(time.Duration(i+1) * LoadInterval)
		if err := s.waitUntil(ctx, scheduled); err != nil {
			return failCollection(collection, err)
		}
		collection.Samples = append(collection.Samples, s.takeSampleAt(ctx, PhaseLoad, scheduled))
		if err := ctx.Err(); err != nil {
			return failCollection(collection, err)
		}
	}
	return collection, nil
}

// CollectIdle waits for 30 minutes without traffic, then collects 15 samples at
// one-minute slots over the following 15 minutes. Traffic during cooldown
// resets the full cooldown. Traffic during sample collection aborts with
// ErrTrafficDuringCollection and preserves the partial raw samples; callers
// must rerun rather than certifying that window.
func (s *Sampler) CollectIdle(ctx context.Context, traffic <-chan struct{}) (Collection, error) {
	if nilInterface(ctx) {
		return Collection{}, fmt.Errorf("memory: context is nil")
	}
	started := s.clock.Now().UTC()
	if started.IsZero() {
		return Collection{}, fmt.Errorf("memory: clock returned a zero idle start time")
	}
	collection := Collection{
		Phase:           PhaseIdle,
		Provenance:      s.provenance,
		Boundaries:      s.Boundaries(),
		IntervalNanos:   int64(IdleInterval),
		CooldownNanos:   int64(IdleCooldown),
		ExpectedSamples: IdleSampleCount,
		StartedAt:       started,
		Samples:         make([]Sample, 0, IdleSampleCount),
	}

	var err error
	traffic, err = s.waitForIdleCooldown(ctx, &collection, traffic)
	if err != nil {
		return failCollection(collection, err)
	}
	if collection.SamplingStartedAt.IsZero() {
		return failCollection(collection, fmt.Errorf("memory: clock returned a zero idle sampling start time"))
	}
	for i := 0; i < IdleSampleCount; i++ {
		scheduled := collection.SamplingStartedAt.Add(time.Duration(i+1) * IdleInterval)
		traffic, err = s.waitForIdleSample(ctx, scheduled, traffic)
		if err != nil {
			return failCollection(collection, err)
		}
		collection.Samples = append(collection.Samples, s.takeSampleAt(ctx, PhaseIdle, scheduled))
		if err := ctx.Err(); err != nil {
			return failCollection(collection, err)
		}
	}
	return collection, nil
}

func (s *Sampler) waitUntil(ctx context.Context, target time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	remaining := target.Sub(s.clock.Now())
	if remaining <= 0 {
		return nil
	}
	timer := s.clock.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C():
		return ctx.Err()
	}
}

func (s *Sampler) waitForIdleCooldown(ctx context.Context, collection *Collection, traffic <-chan struct{}) (<-chan struct{}, error) {
	for {
		if err := ctx.Err(); err != nil {
			return traffic, err
		}
		remaining := IdleCooldown - s.clock.Now().Sub(collection.StartedAt)
		if remaining <= 0 {
			// Prefer a traffic event that arrived at the cooldown boundary over
			// starting the sampling window.
			select {
			case _, ok := <-traffic:
				if ok {
					collection.StartedAt = s.clock.Now().UTC()
					collection.CooldownResets++
					continue
				}
				traffic = nil
				continue
			default:
			}
			collection.SamplingStartedAt = s.clock.Now().UTC()
			return traffic, nil
		}

		timer := s.clock.NewTimer(remaining)
		reset := false
		for !reset {
			select {
			case <-ctx.Done():
				timer.Stop()
				return traffic, ctx.Err()
			case <-timer.C():
				timer.Stop()
				select {
				case _, ok := <-traffic:
					if ok {
						collection.StartedAt = s.clock.Now().UTC()
						collection.CooldownResets++
						reset = true
						continue
					}
					traffic = nil
				default:
				}
				if reset {
					continue
				}
				if err := ctx.Err(); err != nil {
					return traffic, err
				}
				collection.SamplingStartedAt = s.clock.Now().UTC()
				return traffic, nil
			case _, ok := <-traffic:
				if !ok {
					traffic = nil
					continue
				}
				timer.Stop()
				collection.StartedAt = s.clock.Now().UTC()
				collection.CooldownResets++
				reset = true
			}
		}
	}
}

func (s *Sampler) waitForIdleSample(ctx context.Context, target time.Time, traffic <-chan struct{}) (<-chan struct{}, error) {
	for {
		if err := ctx.Err(); err != nil {
			return traffic, err
		}
		remaining := target.Sub(s.clock.Now())
		if remaining <= 0 {
			select {
			case _, ok := <-traffic:
				if ok {
					return traffic, trafficDuringCollection(s.clock.Now())
				}
				traffic = nil
				continue
			default:
				return traffic, nil
			}
		}

		timer := s.clock.NewTimer(remaining)
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return traffic, ctx.Err()
			case <-timer.C():
				timer.Stop()
				// As at the cooldown boundary, traffic wins a simultaneous
				// timer/traffic race.
				select {
				case _, ok := <-traffic:
					if ok {
						return traffic, trafficDuringCollection(s.clock.Now())
					}
					traffic = nil
				default:
				}
				if err := ctx.Err(); err != nil {
					return traffic, err
				}
				return traffic, nil
			case _, ok := <-traffic:
				if !ok {
					traffic = nil
					continue
				}
				timer.Stop()
				return traffic, trafficDuringCollection(s.clock.Now())
			}
		}
	}
}

func trafficDuringCollection(now time.Time) error {
	return fmt.Errorf("%w at %s", ErrTrafficDuringCollection, now.UTC().Format(time.RFC3339Nano))
}

func failCollection(collection Collection, err error) (Collection, error) {
	collection.Error = err.Error()
	return collection, err
}
