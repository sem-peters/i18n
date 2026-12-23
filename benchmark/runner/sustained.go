package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/sempeters/i18n/benchmark/metrics"
)

const (
	// ModeReference requires the complete PERF-002 shape and real adapters.
	ModeReference = "reference"
	// ModeSmoke tests mechanics only and never evaluates acceptance targets.
	ModeSmoke = "smoke"
)

// SustainedConfig defines an open-loop offered-load schedule. The reference
// schedule offers exactly 950 namespace reads, 40 metadata reads, and 10
// single-value writes in every one-second interval for 60 minutes.
type SustainedConfig struct {
	Mode                 string                                     `json:"mode"`
	Backend              string                                     `json:"backend"`
	ProfileVersion       string                                     `json:"profile_version"`
	ProfileSHA256        string                                     `json:"profile_sha256"`
	First1000SHA256      string                                     `json:"first_1000_sha256"`
	ScheduleShape        string                                     `json:"schedule_shape"`
	Duration             time.Duration                              `json:"duration"`
	Warmup               time.Duration                              `json:"warmup"`
	WarmupRule           string                                     `json:"warmup_rule"`
	Interval             time.Duration                              `json:"interval"`
	RequestsPerInterval  int                                        `json:"requests_per_interval"`
	NamespaceReads       int                                        `json:"namespace_reads_per_interval"`
	MetadataReads        int                                        `json:"metadata_reads_per_interval"`
	SingleValueWrites    int                                        `json:"single_value_writes_per_interval"`
	WebSocketClients     int                                        `json:"websocket_clients"`
	Concurrency          int                                        `json:"max_in_flight_operations"`
	RequestTimeout       time.Duration                              `json:"request_timeout"`
	MaxDispatchLag       time.Duration                              `json:"max_dispatch_lag"`
	Seed                 uint64                                     `json:"schedule_seed"`
	ClientThinkTimeModel string                                     `json:"client_think_time_model"`
	RawSamples           io.Writer                                  `json:"-"`
	RawWebSocketEvents   io.Writer                                  `json:"-"`
	Now                  func() time.Time                           `json:"-"`
	Wait                 func(context.Context, time.Duration) error `json:"-"`
	OnMeasurementStart   func()                                     `json:"-"`
	OnMeasurementEnd     func()                                     `json:"-"`
}

// ReferenceSustainedConfig returns the PERF-002 reference schedule. It uses
// no hidden warm-up; any operator warm-up must be a separate recorded run.
func ReferenceSustainedConfig() SustainedConfig {
	return SustainedConfig{
		Mode:                 ModeReference,
		ProfileVersion:       ReferenceProfileVersion,
		ProfileSHA256:        ReferenceProfileSHA256,
		First1000SHA256:      ReferenceFirst1000SHA256,
		ScheduleShape:        ReferenceScheduleShape,
		Duration:             60 * time.Minute,
		Warmup:               0,
		WarmupRule:           "none",
		Interval:             time.Second,
		RequestsPerInterval:  1000,
		NamespaceReads:       950,
		MetadataReads:        40,
		SingleValueWrites:    10,
		WebSocketClients:     100,
		Concurrency:          512,
		RequestTimeout:       10 * time.Second,
		MaxDispatchLag:       100 * time.Millisecond,
		Seed:                 0x5eed1000,
		ClientThinkTimeModel: "none-open-loop",
	}
}

// SmokeSustainedConfig returns an independent, non-normative small smoke
// shape for fast mechanics tests. Normative sequence tests opt into the final
// 1,000-request superblock explicitly; this small shape never certifies it.
func SmokeSustainedConfig() SustainedConfig {
	cfg := ReferenceSustainedConfig()
	cfg.Mode = ModeSmoke
	cfg.ScheduleShape = SmokeScheduleShape
	cfg.Duration = 2 * time.Second
	cfg.Warmup = 0
	cfg.RequestsPerInterval = 100
	cfg.NamespaceReads = 95
	cfg.MetadataReads = 4
	cfg.SingleValueWrites = 1
	cfg.WebSocketClients = 10
	cfg.Concurrency = 200
	cfg.RequestTimeout = 5 * time.Second
	cfg.MaxDispatchLag = time.Second
	cfg.Seed = 0x5eed5005
	return cfg
}

// Validate checks schedule arithmetic and output requirements.
func (c SustainedConfig) Validate() error {
	if c.Mode != ModeReference && c.Mode != ModeSmoke {
		return fmt.Errorf("unknown benchmark mode %q", c.Mode)
	}
	if c.Duration <= 0 || c.Interval <= 0 || c.Duration%c.Interval != 0 {
		return errors.New("duration must be a positive whole number of intervals")
	}
	if c.Warmup != 0 || c.WarmupRule != "none" {
		return errors.New("this runner permits no hidden warm-up; use a separate recorded warm-up run and keep warmup=0/warmup_rule=none")
	}
	if c.RequestsPerInterval <= 0 || c.NamespaceReads < 0 || c.MetadataReads < 0 || c.SingleValueWrites < 0 {
		return errors.New("request counts must be positive/non-negative")
	}
	if c.NamespaceReads+c.MetadataReads+c.SingleValueWrites != c.RequestsPerInterval {
		return errors.New("operation mix does not sum to requests per interval")
	}
	if c.Concurrency <= 0 || c.RequestTimeout <= 0 || c.MaxDispatchLag < 0 {
		return errors.New("concurrency and timeout must be positive; dispatch lag cannot be negative")
	}
	if c.WebSocketClients < 0 {
		return errors.New("WebSocket client count cannot be negative")
	}
	if c.RawSamples == nil || c.RawWebSocketEvents == nil {
		return errors.New("raw sample and raw WebSocket event writers are required")
	}
	if c.Mode == ModeReference {
		if err := validateReferenceProfile(c.ProfileVersion, c.ProfileSHA256, c.First1000SHA256); err != nil {
			return err
		}
		if c.Backend != "sqlite" && c.Backend != "postgres" {
			return errors.New("reference sustained load requires a nonempty sqlite or postgres backend")
		}
		if c.ScheduleShape != ReferenceScheduleShape || c.Duration != 60*time.Minute || c.Interval != time.Second || c.RequestsPerInterval != 1000 ||
			c.NamespaceReads != 950 || c.MetadataReads != 40 || c.SingleValueWrites != 10 ||
			c.WebSocketClients != 100 || c.Concurrency != 512 || c.RequestTimeout != 10*time.Second {
			return errors.New("reference schedule does not match PERF-002")
		}
	}
	return nil
}

// IntervalEvidence proves the offered schedule for one measured interval.
type IntervalEvidence struct {
	Interval            int       `json:"interval"`
	ScheduledAt         time.Time `json:"scheduled_at"`
	Scheduled           int       `json:"scheduled"`
	Offered             int       `json:"offered"`
	NamespaceReads      int       `json:"namespace_reads"`
	MetadataReads       int       `json:"metadata_reads"`
	SingleValueWrites   int       `json:"single_value_writes"`
	Dispatched          int       `json:"dispatched"`
	Started             int       `json:"started"`
	Completed           int       `json:"completed"`
	Good                int       `json:"good"`
	Failed              int       `json:"failed"`
	Timeouts            int       `json:"timeouts"`
	SaturationFailures  int       `json:"saturation_failures"`
	MaxDispatchLagNanos int64     `json:"max_dispatch_lag_nanos"`
	MaxStartLagNanos    int64     `json:"max_start_lag_nanos"`
}

// RawSample is one offered operation. Errors and timeouts remain in the
// latency sample set; fallback timing is explicitly marked and disqualifies
// reference kernel-timing completeness. TargetAttempted starts immediately
// before Target.Do, and TargetCompleted follows its return regardless of outcome.
// Good is always a subset of TargetCompleted.
type RawSample struct {
	RecordType string `json:"record_type"`
	Mode       string `json:"mode"`
	Backend    string `json:"backend"`
	// Sequence is the global offered ordinal and the Request.Sequence sent to
	// Target.Do. Concurrent completion order does not change this identity.
	Sequence            uint64 `json:"sequence"`
	Subject             string `json:"subject"`
	SubjectOrdinal      uint64 `json:"subject_ordinal"`
	OperationOrdinal    uint64 `json:"operation_ordinal"`
	SuperblockOrdinal   uint64 `json:"superblock_ordinal"`
	OrdinalInSuperblock uint64 `json:"ordinal_in_superblock"`

	SubjectRequestOrdinal uint64 `json:"subject_request_ordinal"`
	// WriteOrdinal is the scheduler-assigned write ordinal and equals
	// OperationOrdinal on every write record, including zero and failures before
	// request construction. It is nil for reads. TargetWriteOrdinal preserves the
	// exact Request.WriteOrdinal supplied to Target.Do and is present exactly for
	// target-attempted writes, allowing independent mismatch/repeat checks.
	WriteOrdinal         *uint64       `json:"writeOrdinal,omitempty"`
	TargetWriteOrdinal   *uint64       `json:"targetWriteOrdinal,omitempty"`
	Interval             int           `json:"interval"`
	Operation            Operation     `json:"operation"`
	Application          string        `json:"application,omitempty"`
	Environment          string        `json:"environment,omitempty"`
	Namespace            string        `json:"namespace,omitempty"`
	Key                  string        `json:"key,omitempty"`
	Locale               string        `json:"locale,omitempty"`
	IdempotencyKey       string        `json:"idempotency_key,omitempty"`
	ScheduledAt          time.Time     `json:"scheduled_at"`
	StartedAt            time.Time     `json:"started_at"`
	EndedAt              time.Time     `json:"ended_at"`
	DispatchLagNanos     int64         `json:"dispatch_lag_nanos"`
	ClientDurationNanos  int64         `json:"client_duration_nanos"`
	LatencyNanos         int64         `json:"latency_nanos"`
	LatencyBasis         string        `json:"latency_basis"`
	ServerDurationNanos  *int64        `json:"server_duration_nanos,omitempty"`
	ServerDurationBasis  string        `json:"server_duration_basis,omitempty"`
	ServerTiming         *ServerTiming `json:"server_timing,omitempty"`
	StatusCode           int           `json:"status_code"`
	BytesReceived        int64         `json:"bytes_received"`
	PayloadSHA256        string        `json:"payload_sha256,omitempty"`
	ExpectedSHA256       string        `json:"expected_sha256,omitempty"`
	ValueCount           int64         `json:"value_count"`
	ExpectedValueCount   int64         `json:"expected_value_count"`
	AllPresentNonEmpty   bool          `json:"all_present_non_empty"`
	Format               string        `json:"format,omitempty"`
	ContentEncoding      string        `json:"content_encoding,omitempty"`
	TargetAttempted      bool          `json:"targetAttempted"`
	TargetCompleted      bool          `json:"targetCompleted"`
	Good                 bool          `json:"good"`
	Error                string        `json:"error,omitempty"`
	ContractError        string        `json:"contract_error,omitempty"`
	Timeout              bool          `json:"timeout"`
	EventCommitted       bool          `json:"event_committed"`
	EventSequence        uint64        `json:"event_sequence,omitempty"`
	ExpectedWSRecipients int           `json:"expected_ws_recipients,omitempty"`
}

// RawWebSocketEvent is one received event or client error.
type RawWebSocketEvent struct {
	RecordType string    `json:"record_type"`
	Mode       string    `json:"mode"`
	Backend    string    `json:"backend"`
	ClientID   int       `json:"client_id"`
	Sequence   uint64    `json:"sequence,omitempty"`
	ReceivedAt time.Time `json:"received_at"`
	Bytes      int64     `json:"bytes,omitempty"`
	EventType  string    `json:"event_type,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// OperationSummary contains exact nearest-rank calculations over all attempted
// operations, including errors and timeouts. Client-observed and valid
// kernel-final-byte distributions are published separately with raw and sorted
// durations; reference thresholds never substitute client time for server time.
type OperationSummary struct {
	Scheduled                int64   `json:"scheduled"`
	Offered                  int64   `json:"offered"`
	Dispatched               int64   `json:"dispatched"`
	Started                  int64   `json:"started"`
	Completed                int64   `json:"completed"`
	Good                     int64   `json:"good"`
	Failed                   int64   `json:"failed"`
	Errors                   int64   `json:"errors"`
	Timeouts                 int64   `json:"timeouts"`
	SaturationFailures       int64   `json:"saturation_failures"`
	ContractErrors           int64   `json:"contract_errors"`
	GoodputPerSecond         float64 `json:"goodput_per_second"`
	LatencySamples           int     `json:"latency_samples"`
	LatencyBasis             string  `json:"latency_basis"`
	KernelTimingSamples      int     `json:"kernel_timing_samples"`
	FallbackTimingSamples    int     `json:"fallback_timing_samples"`
	P50Nanos                 int64   `json:"p50_nanos"`
	P95Nanos                 int64   `json:"p95_nanos"`
	P99Nanos                 int64   `json:"p99_nanos"`
	MaxNanos                 int64   `json:"max_nanos"`
	MeanNanos                float64 `json:"mean_nanos"`
	P95NearestRank           int     `json:"p95_nearest_rank"`
	CalculationError         string  `json:"calculation_error,omitempty"`
	SortedLatencyNanos       []int64 `json:"sorted_latency_nanos"`
	ServerLatencyNanos       []int64 `json:"server_latency_nanos"`
	SortedServerLatencyNanos []int64 `json:"sorted_server_latency_nanos"`
	ServerLatencyBasis       string  `json:"server_latency_basis"`
	ServerP95Nanos           int64   `json:"server_p95_nanos"`
	ServerP95NearestRank     int     `json:"server_p95_nearest_rank"`
	ServerMaxNanos           int64   `json:"server_max_nanos"`
	ServerCalculationError   string  `json:"server_calculation_error,omitempty"`
}

// WebSocketSummary reports connection and delivery evidence without retaining
// translation content.
type WebSocketSummary struct {
	ConfiguredClients int         `json:"configured_clients"`
	ConnectedClients  int         `json:"connected_clients"`
	AuthorizedClients int         `json:"authorized_clients"`
	ConnectionErrors  int64       `json:"connection_errors"`
	ReceiveErrors     int64       `json:"receive_errors"`
	ReceivedEvents    int64       `json:"received_events"`
	ExpectedEvents    int64       `json:"expected_events"`
	DeliveryRatio     float64     `json:"delivery_ratio"`
	SequenceGaps      int64       `json:"sequence_gaps"`
	DuplicateEvents   int64       `json:"duplicate_events"`
	OutOfOrderEvents  int64       `json:"out_of_order_events"`
	BytesReceived     int64       `json:"bytes_received"`
	RawEvents         RawEvidence `json:"raw_events"`
}

// SustainedSummary is the machine-readable runner result.
type SustainedSummary struct {
	Suite                 string                      `json:"suite"`
	RequirementIDs        []string                    `json:"requirement_ids"`
	Mode                  string                      `json:"mode"`
	Synthetic             bool                        `json:"synthetic"`
	AcceptanceEligible    bool                        `json:"acceptance_eligible"`
	PerformanceStatus     string                      `json:"performance_status"`
	Identity              Identity                    `json:"identity"`
	Config                SustainedConfig             `json:"config"`
	StartedAt             time.Time                   `json:"started_at"`
	EndedAt               time.Time                   `json:"ended_at"`
	ElapsedNanos          int64                       `json:"elapsed_nanos"`
	Intervals             []IntervalEvidence          `json:"intervals"`
	OfferedLoadMaintained bool                        `json:"offered_load_maintained"`
	Operations            map[string]OperationSummary `json:"operations"`
	TotalScheduled        int64                       `json:"total_scheduled"`
	TotalOffered          int64                       `json:"total_offered"`
	TotalDispatched       int64                       `json:"total_dispatched"`
	TotalStarted          int64                       `json:"total_started"`
	TotalCompleted        int64                       `json:"total_completed"`
	TotalGood             int64                       `json:"total_good"`
	TotalFailed           int64                       `json:"total_failed"`
	TotalErrors           int64                       `json:"total_errors"`
	TotalTimeouts         int64                       `json:"total_timeouts"`
	TotalContractErrors   int64                       `json:"total_contract_errors"`
	ErrorRatio            float64                     `json:"error_ratio"`
	GoodputPerSecond      float64                     `json:"goodput_per_second"`
	WebSockets            WebSocketSummary            `json:"websockets"`
	RawSamples            RawEvidence                 `json:"raw_samples"`
	Coverage              CoverageEvidence            `json:"coverage"`
	SubjectCoverage       []SubjectOperationCoverage  `json:"subject_coverage"`
	Checks                map[string]Check            `json:"checks"`
	Limitations           []string                    `json:"limitations,omitempty"`
}

type sustainedRunner struct {
	cfg        SustainedConfig
	target     Target
	requests   RequestFactory
	websockets WebSocketFactory

	raw   *RawWriter
	rawWS *RawWriter
	now   func() time.Time
	wait  func(context.Context, time.Duration) error

	mu               sync.Mutex
	samples          map[Operation][]int64
	serverSamples    map[Operation][]int64
	kernelSamples    map[Operation]int
	fallbackSamples  map[Operation]int
	counts           map[Operation]*operationCounts
	intervals        []IntervalEvidence
	intervalDone     map[int]int
	intervalCounts   map[int]*sustainedIntervalCounts
	intervalStartLag map[int]time.Duration
	idempotencyKeys  map[string]struct{}
	ws               WebSocketSummary
	wsLastSequence   map[int]uint64
	wsSeenSequences  map[int]map[uint64]struct{}
	wsConnected      map[int]bool
	wsAuthorized     map[int]bool
	expectedWS       int64
	expectedWSSeq    map[uint64]struct{}
	rawAttempts      uint64
	rawWSAttempts    uint64
	evidenceErr      error
	coverage         *coverageTracker
}

type operationCounts struct {
	scheduled  int64
	offered    int64
	dispatched int64
	started    int64
	completed  int64
	good       int64
	failed     int64
	errors     int64
	timeouts   int64
	saturation int64
	contract   int64
}

type sustainedIntervalCounts struct {
	started    int
	good       int
	failed     int
	timeouts   int
	saturation int
}

// RunSustained executes the open-loop mixed-load schedule. It does not wait
// for one interval's requests before offering the next interval.
func RunSustained(ctx context.Context, cfg SustainedConfig, target Target, requests RequestFactory, sockets WebSocketFactory) (SustainedSummary, error) {
	if target == nil || requests == nil {
		return SustainedSummary{}, errors.New("target and request factory are required")
	}
	if err := cfg.Validate(); err != nil {
		return SustainedSummary{}, err
	}
	if cfg.Mode == ModeReference && cfg.WebSocketClients > 0 && sockets == nil {
		return SustainedSummary{}, errors.New("reference run requires an authorized WebSocket factory")
	}
	r := &sustainedRunner{
		cfg: cfg, target: target, requests: requests, websockets: sockets,
		raw: NewRawWriter(cfg.RawSamples), rawWS: NewRawWriter(cfg.RawWebSocketEvents),
		now: cfg.Now, wait: cfg.Wait,
		samples: make(map[Operation][]int64), serverSamples: make(map[Operation][]int64), kernelSamples: make(map[Operation]int),
		fallbackSamples: make(map[Operation]int), counts: make(map[Operation]*operationCounts),
		intervalDone: make(map[int]int), intervalCounts: make(map[int]*sustainedIntervalCounts), intervalStartLag: make(map[int]time.Duration),
		idempotencyKeys: make(map[string]struct{}), wsLastSequence: make(map[int]uint64),
		wsSeenSequences: make(map[int]map[uint64]struct{}), expectedWSSeq: make(map[uint64]struct{}),
		wsConnected: make(map[int]bool), wsAuthorized: make(map[int]bool),
		coverage: newCoverageTracker(),
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.wait == nil {
		r.wait = waitDuration
	}
	for _, op := range []Operation{OperationNamespaceRead, OperationMetadataRead, OperationSingleValueWrite} {
		r.counts[op] = &operationCounts{}
	}

	identity, identityErr := identifyTarget(ctx, target, cfg.Backend, requests.DatasetIdentity())
	if cfg.Mode == ModeReference {
		if err := ValidateReferenceIdentity(identity, identityErr); err != nil {
			return SustainedSummary{}, err
		}
	}
	stopWS := r.startWebSockets(ctx)
	scheduleStarted := r.now()
	measurementStarted := scheduleStarted.Add(cfg.Warmup)
	runErr := r.runSchedule(ctx, scheduleStarted)
	stopWS()
	ended := r.now()
	runErr = errors.Join(runErr, r.rawWS.Err(), r.evidenceError())
	summary := r.summary(identity, identityErr, measurementStarted, ended, runErr)
	return summary, runErr
}

func identifyTarget(ctx context.Context, target Target, backend string, dataset DatasetIdentity) (Identity, error) {
	identity := Identity{Backend: backend, Dataset: dataset, Synthetic: true, IdentityNote: "target did not provide identity"}
	if provider, ok := target.(IdentityProvider); ok {
		provided, err := provider.BenchmarkIdentity(ctx)
		if err != nil {
			return identity, err
		}
		identity = provided
		if identity.Backend == "" {
			identity.Backend = backend
		}
		if identity.Dataset.Schema == "" {
			identity.Dataset = dataset
		} else if identity.Dataset != dataset {
			return identity, fmt.Errorf("target and request-factory dataset identities do not match")
		}
	}
	if backend != "" && identity.Backend != backend {
		return identity, fmt.Errorf("configured backend %q does not match target backend %q", backend, identity.Backend)
	}
	return identity, ValidateIdentity(identity)
}

func waitDuration(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *sustainedRunner) setEvidenceError(err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	r.evidenceErr = errors.Join(r.evidenceErr, err)
	r.mu.Unlock()
}

func (r *sustainedRunner) evidenceError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.evidenceErr
}

func (r *sustainedRunner) writeRawWS(v any) error {
	r.mu.Lock()
	r.rawWSAttempts++
	r.mu.Unlock()
	if err := r.rawWS.Write(v); err != nil {
		r.setEvidenceError(fmt.Errorf("write raw WebSocket evidence: %w", err))
		return err
	}
	return nil
}

type sustainedJob struct {
	op               Operation
	sequence         uint64
	operationOrdinal uint64
	interval         int
	scheduledAt      time.Time
	measured         bool
}

type sustainedClientPool struct {
	jobs chan sustainedJob
	idle chan struct{}
}

func newSustainedClientPool(size int) *sustainedClientPool {
	pool := &sustainedClientPool{jobs: make(chan sustainedJob, size), idle: make(chan struct{}, size)}
	for i := 0; i < size; i++ {
		pool.idle <- struct{}{}
	}
	return pool
}

func (p *sustainedClientPool) dispatch(job sustainedJob) bool {
	select {
	case <-p.idle:
		select {
		case p.jobs <- job:
			return true
		default:
			p.idle <- struct{}{}
			return false
		}
	default:
		return false
	}
}

func (r *sustainedRunner) runSchedule(ctx context.Context, started time.Time) error {
	measuredIntervals := int(r.cfg.Duration / r.cfg.Interval)
	warmupIntervals := int(r.cfg.Warmup / r.cfg.Interval)
	totalIntervals := warmupIntervals + measuredIntervals
	pool := newSustainedClientPool(r.cfg.Concurrency)
	var workers sync.WaitGroup
	workers.Add(r.cfg.Concurrency)
	for i := 0; i < r.cfg.Concurrency; i++ {
		go func() {
			defer workers.Done()
			for job := range pool.jobs {
				if err := ctx.Err(); err != nil {
					ended := r.now()
					r.record(job.op, Request{}, Result{}, err, IsTimeout(ctx, err), job.sequence, job.operationOrdinal, job.interval, job.scheduledAt, time.Time{}, ended, job.measured)
				} else {
					r.execute(ctx, job.op, job.sequence, job.operationOrdinal, job.interval, job.scheduledAt, job.measured)
				}
				pool.idle <- struct{}{}
			}
		}()
	}
	operationOrdinals := make(map[Operation]uint64)
	var scheduleErr error

	if warmupIntervals == 0 && r.cfg.OnMeasurementStart != nil {
		r.cfg.OnMeasurementStart()
	}

schedule:
	for interval := 0; interval < totalIntervals; interval++ {
		if err := ctx.Err(); err != nil {
			scheduleErr = err
			break
		}
		if interval == warmupIntervals && warmupIntervals > 0 && r.cfg.OnMeasurementStart != nil {
			r.cfg.OnMeasurementStart()
		}
		measured := interval >= warmupIntervals
		intervalStart := started.Add(time.Duration(interval) * r.cfg.Interval)
		ops := deterministicOperations(r.cfg)
		evidence := IntervalEvidence{
			Interval: interval, ScheduledAt: intervalStart,
			NamespaceReads: r.cfg.NamespaceReads, MetadataReads: r.cfg.MetadataReads,
			SingleValueWrites: r.cfg.SingleValueWrites,
		}
		if measured {
			r.mu.Lock()
			r.intervals = append(r.intervals, evidence)
			r.intervalCounts[interval] = &sustainedIntervalCounts{}
			r.mu.Unlock()
		}
		for position, op := range ops {
			scheduledAt := intervalStart.Add(time.Duration(position) * r.cfg.Interval / time.Duration(len(ops)))
			if err := r.wait(ctx, scheduledAt.Sub(r.now())); err != nil {
				scheduleErr = err
				break schedule
			}
			dispatchedAt := r.now()
			lag := dispatchedAt.Sub(scheduledAt)
			if lag < 0 {
				lag = 0
			}
			sequence := uint64(interval)*uint64(r.cfg.RequestsPerInterval) + uint64(position)
			operationOrdinal := operationOrdinals[op]
			operationOrdinals[op]++
			if isNormativeSuperblockConfig(r.cfg) {
				normative := normativeOperationAt(sequence)
				if normative.operation != op || normative.sequence.OperationOrdinal != operationOrdinal {
					scheduleErr = fmt.Errorf("normative schedule mismatch at global ordinal %d: operation=%q ordinal=%d, expected operation=%q ordinal=%d",
						sequence, op, operationOrdinal, normative.operation, normative.sequence.OperationOrdinal)
					break schedule
				}
				operationOrdinal = normative.sequence.OperationOrdinal
			}
			job := sustainedJob{op: op, sequence: sequence, operationOrdinal: operationOrdinal, interval: interval, scheduledAt: scheduledAt, measured: measured}
			if measured && r.coverage != nil {
				if err := r.coverage.offer(op, sequence, operationOrdinal); err != nil {
					scheduleErr = err
					break schedule
				}
			}
			if measured {
				r.mu.Lock()
				r.counts[op].scheduled++
				r.counts[op].offered++
				idx := len(r.intervals) - 1
				r.intervals[idx].Scheduled++
				r.intervals[idx].Offered++
				if lag > time.Duration(r.intervals[idx].MaxDispatchLagNanos) {
					r.intervals[idx].MaxDispatchLagNanos = lag.Nanoseconds()
				}
				r.mu.Unlock()
			}
			if !pool.dispatch(job) {
				ended := r.now()
				err := fmt.Errorf("offered-load failure: all %d virtual clients are saturated", r.cfg.Concurrency)
				r.recordWithType(op, Request{}, Result{}, err, false, sequence, operationOrdinal, interval, scheduledAt, time.Time{}, ended, measured, "offered_load_failure", false, false)
				continue
			}
			if measured {
				r.mu.Lock()
				r.counts[op].dispatched++
				idx := len(r.intervals) - 1
				r.intervals[idx].Dispatched++
				r.mu.Unlock()
			}
		}
	}
	close(pool.jobs)
	workers.Wait()
	if r.cfg.OnMeasurementEnd != nil {
		r.cfg.OnMeasurementEnd()
	}
	r.mu.Lock()
	for i := range r.intervals {
		interval := r.intervals[i].Interval
		r.intervals[i].Completed = r.intervalDone[interval]
		if counts := r.intervalCounts[interval]; counts != nil {
			r.intervals[i].Started = counts.started
			r.intervals[i].Good = counts.good
			r.intervals[i].Failed = counts.failed
			r.intervals[i].Timeouts = counts.timeouts
			r.intervals[i].SaturationFailures = counts.saturation
		}
		r.intervals[i].MaxStartLagNanos = r.intervalStartLag[interval].Nanoseconds()
	}
	r.mu.Unlock()
	return errors.Join(scheduleErr, r.raw.Err(), r.rawWS.Err(), r.evidenceError())
}

func deterministicOperations(cfg SustainedConfig) []Operation {
	ops := make([]Operation, 0, cfg.RequestsPerInterval)
	blocks := cfg.RequestsPerInterval / ReferenceSuperblockRequests
	standardBlocks := blocks > 0 && (cfg.ScheduleShape == ReferenceScheduleShape || cfg.ScheduleShape == "") &&
		cfg.RequestsPerInterval == blocks*ReferenceSuperblockRequests &&
		cfg.NamespaceReads == blocks*950 && cfg.MetadataReads == blocks*40 && cfg.SingleValueWrites == blocks*10
	if standardBlocks {
		for ordinal := 0; ordinal < cfg.RequestsPerInterval; ordinal++ {
			ops = append(ops, normativeOperationAt(uint64(ordinal)).operation)
		}
		return ops
	}
	// Nonstandard smoke shapes remain deterministic, but are not represented as
	// the normative superblock reference schedule.
	for i := 0; i < cfg.NamespaceReads; i++ {
		ops = append(ops, OperationNamespaceRead)
	}
	for i := 0; i < cfg.MetadataReads; i++ {
		ops = append(ops, OperationMetadataRead)
	}
	for i := 0; i < cfg.SingleValueWrites; i++ {
		ops = append(ops, OperationSingleValueWrite)
	}
	return ops
}

func (r *sustainedRunner) execute(ctx context.Context, op Operation, sequence, operationOrdinal uint64, interval int, scheduledAt time.Time, measured bool) {
	started := r.now()
	if measured {
		r.mu.Lock()
		r.counts[op].started++
		if counts := r.intervalCounts[interval]; counts != nil {
			counts.started++
		}
		lag := started.Sub(scheduledAt)
		if lag < 0 {
			lag = 0
		}
		if lag > r.intervalStartLag[interval] {
			r.intervalStartLag[interval] = lag
		}
		r.mu.Unlock()
	}
	requestCtx, cancel := context.WithDeadline(ctx, scheduledAt.Add(r.cfg.RequestTimeout))
	defer cancel()
	sequenceEvidence := newOperationSequence(sequence, operationOrdinal)
	fail := func(request Request, err error) {
		ended := r.now()
		r.record(op, request, Result{}, err, IsTimeout(requestCtx, err), sequence, sequenceEvidence.OperationOrdinal, interval, scheduledAt, started, ended, measured)
	}
	if r.cfg.Mode == ModeReference {
		if _, ok := r.requests.(OperationOrdinalRequestFactory); !ok {
			fail(Request{}, errors.New("reference sustained load requires OperationOrdinalRequestFactory"))
			return
		}
	}
	request, err := newOperationRequest(requestCtx, r.requests, op, sequenceEvidence)
	if err == nil {
		err = requestCtx.Err()
	}
	if err != nil {
		fail(Request{}, err)
		return
	}
	request.Operation = op
	request.Sequence = sequence
	if request.Subject == "" {
		request.Subject = strconv.FormatUint(sequenceEvidence.SubjectOrdinal, 10)
	}
	if r.cfg.Mode == ModeReference && op == OperationSingleValueWrite {
		if request.WriteOrdinal != operationOrdinal {
			fail(request, fmt.Errorf("write ordinal %d does not match assigned ordinal %d", request.WriteOrdinal, operationOrdinal))
			return
		}
		if request.BaseRevision != "1" {
			fail(request, fmt.Errorf("write base revision %q does not match reference revision 1", request.BaseRevision))
			return
		}
	}
	if op == OperationSingleValueWrite {
		if !ValidULID(request.IdempotencyKey) {
			fail(request, fmt.Errorf("single-value write has an invalid canonical ULID"))
			return
		}
		r.mu.Lock()
		_, duplicate := r.idempotencyKeys[request.IdempotencyKey]
		if !duplicate {
			r.idempotencyKeys[request.IdempotencyKey] = struct{}{}
		}
		r.mu.Unlock()
		if duplicate {
			fail(request, fmt.Errorf("single-value write reuses an idempotency key within the run"))
			return
		}
	}
	if err := requestCtx.Err(); err != nil {
		fail(request, err)
		return
	}
	if measured && r.coverage != nil {
		if err := r.coverage.attempt(request, op, sequence, operationOrdinal); err != nil {
			fail(request, err)
			return
		}
	}
	result, callErr := r.target.Do(requestCtx, request)
	ended := r.now()
	timedOut := IsTimeout(requestCtx, callErr)
	cancel()
	r.recordTarget(op, request, result, callErr, timedOut, sequence, sequenceEvidence.OperationOrdinal, interval, scheduledAt, started, ended, measured)
}

func newOperationRequest(ctx context.Context, factory RequestFactory, op Operation, sequence OperationSequence) (Request, error) {
	if ordinalFactory, ok := factory.(OperationOrdinalRequestFactory); ok {
		return ordinalFactory.NewRequestAtOrdinal(ctx, op, sequence)
	}
	return factory.NewRequest(ctx, op, sequence.GlobalSequence)
}

func (r *sustainedRunner) record(op Operation, request Request, result Result, callErr error, timedOut bool, sequence, operationOrdinal uint64, interval int, scheduledAt, started, ended time.Time, measured bool) {
	r.recordWithType(op, request, result, callErr, timedOut, sequence, operationOrdinal, interval, scheduledAt, started, ended, measured, "sustained_operation", false, false)
}

func (r *sustainedRunner) recordTarget(op Operation, request Request, result Result, callErr error, timedOut bool, sequence, operationOrdinal uint64, interval int, scheduledAt, started, ended time.Time, measured bool) {
	r.recordWithType(op, request, result, callErr, timedOut, sequence, operationOrdinal, interval, scheduledAt, started, ended, measured, "sustained_operation", true, true)
}

func (r *sustainedRunner) recordWithType(op Operation, request Request, result Result, callErr error, timedOut bool, sequence, operationOrdinal uint64, interval int, scheduledAt, started, ended time.Time, measured bool, recordType string, targetAttempted, targetCompleted bool) {
	clientDuration := ended.Sub(scheduledAt)
	if clientDuration < 0 {
		clientDuration = 0
	}
	// Percentiles use one client-observed basis. Kernel evidence remains in the
	// raw sample and is counted separately instead of being mixed into latency.
	latency := clientDuration
	basis := TimingClientObserved
	kernelValid := result.ServerTiming.ValidForReference()
	if result.TimingError != "" {
		r.setEvidenceError(fmt.Errorf("operation %d server timing: %s", sequence, result.TimingError))
	}
	contractErr := validateResultContract(request, result, callErr)
	good := targetAttempted && targetCompleted && !timedOut && callErr == nil && result.StatusCode >= 200 && result.StatusCode < 300 && contractErr == ""
	errorMessage := ErrorString(callErr)
	if errorMessage == "" && timedOut {
		errorMessage = context.DeadlineExceeded.Error()
	}
	if errorMessage == "" && (result.StatusCode < 200 || result.StatusCode >= 300) {
		errorMessage = fmt.Sprintf("HTTP status %d", result.StatusCode)
	}
	startLag := time.Duration(0)
	if !started.IsZero() {
		startLag = started.Sub(scheduledAt)
		if startLag < 0 {
			startLag = 0
		}
	}
	sequenceEvidence := newOperationSequence(sequence, operationOrdinal)
	subject := request.Subject
	if subject == "" {
		subject = strconv.FormatUint(sequenceEvidence.SubjectOrdinal, 10)
	}
	var writeOrdinal, targetWriteOrdinal *uint64
	if op == OperationSingleValueWrite {
		assigned := operationOrdinal
		writeOrdinal = &assigned
		if targetAttempted {
			observed := request.WriteOrdinal
			targetWriteOrdinal = &observed
		}
	}
	var serverDuration *int64
	serverBasis := ""
	if kernelValid {
		value := result.ServerTiming.DurationNanos
		serverDuration = &value
		serverBasis = TimingKernelFinalByte
	}
	sample := RawSample{
		RecordType: recordType, Mode: r.cfg.Mode, Backend: r.cfg.Backend,
		Sequence: sequence, Subject: subject, SubjectOrdinal: sequenceEvidence.SubjectOrdinal,
		OperationOrdinal: operationOrdinal, SuperblockOrdinal: sequenceEvidence.SuperblockOrdinal,
		OrdinalInSuperblock: sequenceEvidence.OrdinalInSuperblock, SubjectRequestOrdinal: sequenceEvidence.SubjectRequestOrdinal,
		WriteOrdinal: writeOrdinal, TargetWriteOrdinal: targetWriteOrdinal,
		Interval: interval, Operation: op,
		Application: request.Application, Environment: request.Environment, Namespace: request.Namespace,
		Key: request.Key, Locale: request.Locale, IdempotencyKey: request.IdempotencyKey, ScheduledAt: scheduledAt, StartedAt: started, EndedAt: ended,
		DispatchLagNanos: startLag.Nanoseconds(), ClientDurationNanos: clientDuration.Nanoseconds(),
		LatencyNanos: latency.Nanoseconds(), LatencyBasis: basis,
		ServerDurationNanos: serverDuration, ServerDurationBasis: serverBasis, ServerTiming: result.ServerTiming,
		StatusCode: result.StatusCode, BytesReceived: result.BytesReceived, PayloadSHA256: result.PayloadSHA256,
		ExpectedSHA256: request.ExpectedPayloadSHA256, ValueCount: result.ValueCount,
		ExpectedValueCount: request.ExpectedValueCount, AllPresentNonEmpty: result.AllPresentNonEmpty,
		Format: result.Format, ContentEncoding: result.ContentEncoding,
		TargetAttempted: targetAttempted, TargetCompleted: targetCompleted, Good: good,
		Error: errorMessage, ContractError: contractErr, Timeout: timedOut,
		EventCommitted: result.EventCommitted, EventSequence: result.EventSequence,
		ExpectedWSRecipients: result.ExpectedWSRecipients,
	}

	if measured {
		if targetCompleted && r.coverage != nil {
			if err := r.coverage.complete(request, op, sequence, operationOrdinal, good); err != nil {
				r.setEvidenceError(err)
			}
		}
		r.mu.Lock()
		counts := r.counts[op]
		intervalCounts := r.intervalCounts[interval]
		counts.completed++
		if good {
			counts.good++
			if intervalCounts != nil {
				intervalCounts.good++
			}
		} else {
			counts.failed++
			counts.errors++
			if intervalCounts != nil {
				intervalCounts.failed++
			}
		}
		if timedOut {
			counts.timeouts++
			if intervalCounts != nil {
				intervalCounts.timeouts++
			}
		}
		if recordType == "offered_load_failure" {
			counts.saturation++
			if intervalCounts != nil {
				intervalCounts.saturation++
			}
		}
		if contractErr != "" {
			counts.contract++
		}
		r.samples[op] = append(r.samples[op], latency.Nanoseconds())
		if kernelValid {
			if r.serverSamples == nil {
				r.serverSamples = make(map[Operation][]int64)
			}
			r.serverSamples[op] = append(r.serverSamples[op], result.ServerTiming.DurationNanos)
			r.kernelSamples[op]++
		} else {
			r.fallbackSamples[op]++
		}
		r.intervalDone[interval]++
		if op == OperationSingleValueWrite && good && result.EventCommitted {
			// Expectation comes from the committed write and configured
			// subscription matrix, never from the target's recipient attestation.
			r.expectedWS += int64(r.cfg.WebSocketClients)
			r.expectedWSSeq[result.EventSequence] = struct{}{}
		}
		r.rawAttempts++
		r.mu.Unlock()
		if err := r.raw.Write(sample); err != nil {
			r.setEvidenceError(err)
			return
		}
	}
}

func validateResultContract(request Request, result Result, callErr error) string {
	if callErr != nil {
		return ""
	}
	if request.Operation == OperationNamespaceRead || request.Operation == OperationFullEnvironmentRead {
		if request.Format != FormatCanonicalJSON {
			return "request does not explicitly require canonical JSON"
		}
		if request.ContentEncoding != EncodingIdentity {
			return "request does not explicitly require identity encoding"
		}
		if result.Format != FormatCanonicalJSON {
			return "response format is not canonical-json"
		}
		if result.ContentEncoding != EncodingIdentity {
			return "response does not explicitly attest identity encoding"
		}
		if request.ExpectedValueCount <= 0 {
			return "request has no expected reference value count"
		}
		if result.ValueCount != request.ExpectedValueCount {
			return fmt.Sprintf("value count %d does not match expected %d", result.ValueCount, request.ExpectedValueCount)
		}
		if !request.ExpectAllPresentNonEmpty {
			return "request does not require the all-present/non-empty reference view"
		}
		if !result.AllPresentNonEmpty {
			return "reference view contains missing or empty values"
		}
		if request.ExpectedPayloadSHA256 == "" {
			return "request has no expected canonical payload SHA-256"
		}
		if result.PayloadSHA256 != request.ExpectedPayloadSHA256 {
			return "canonical payload SHA-256 does not match the reference view"
		}
	}
	if request.Operation == OperationSingleValueWrite {
		if !ValidULID(request.IdempotencyKey) {
			return "single-value write has no valid canonical ULID"
		}
		if !result.EventCommitted {
			return "single-value write has no committed event evidence"
		}
		if result.EventSequence == 0 {
			return "single-value write has no committed event sequence"
		}
	}
	return ""
}

func (r *sustainedRunner) summary(identity Identity, identityErr error, started, ended time.Time, runErr error) SustainedSummary {
	r.reconcileWebSocketGaps()
	webSocketHighWaterValid := r.websocketHighWaterMarksValid()
	r.mu.Lock()
	defer r.mu.Unlock()
	elapsed := ended.Sub(started).Seconds()
	if elapsed <= 0 {
		elapsed = r.cfg.Duration.Seconds()
	}
	s := SustainedSummary{
		Suite: "sustained_mixed_load", RequirementIDs: []string{"PERF-002", "PERF-004", "PERF-005", "SEC-004"},
		Mode: r.cfg.Mode, Synthetic: identity.Synthetic, Identity: identity, Config: r.cfg,
		StartedAt: started, EndedAt: ended, ElapsedNanos: ended.Sub(started).Nanoseconds(),
		Intervals: append([]IntervalEvidence(nil), r.intervals...), Operations: make(map[string]OperationSummary),
		WebSockets: r.ws, RawSamples: rawEvidence(r.raw), Checks: make(map[string]Check),
		PerformanceStatus: "not_measured",
	}
	if r.coverage != nil {
		s.Coverage, s.SubjectCoverage = r.coverage.summary()
	}
	s.WebSockets.RawEvents = rawEvidence(r.rawWS)
	if identityErr != nil {
		s.Limitations = append(s.Limitations, identityErr.Error())
	}
	if runErr != nil {
		s.Limitations = append(s.Limitations, runErr.Error())
	}
	metricsValid := true
	for op, counts := range r.counts {
		values := append([]int64(nil), r.samples[op]...)
		os := summarizeOperation(values)
		if os.CalculationError != "" {
			metricsValid = false
			s.Limitations = append(s.Limitations, string(op)+": "+os.CalculationError)
		}
		os.Scheduled = counts.scheduled
		os.Offered = counts.offered
		os.Dispatched = counts.dispatched
		os.Started = counts.started
		os.Completed = counts.completed
		os.Good = counts.good
		os.Failed = counts.failed
		os.Errors = counts.errors
		os.Timeouts = counts.timeouts
		os.SaturationFailures = counts.saturation
		os.ContractErrors = counts.contract
		os.GoodputPerSecond = float64(counts.good) / elapsed
		os.KernelTimingSamples = r.kernelSamples[op]
		os.FallbackTimingSamples = r.fallbackSamples[op]
		serverValues := append([]int64(nil), r.serverSamples[op]...)
		serverSummary := summarizeOperation(serverValues)
		os.ServerLatencyNanos = serverValues
		os.SortedServerLatencyNanos = serverSummary.SortedLatencyNanos
		os.ServerLatencyBasis = TimingKernelFinalByte
		os.ServerP95Nanos = serverSummary.P95Nanos
		os.ServerP95NearestRank = serverSummary.P95NearestRank
		os.ServerMaxNanos = serverSummary.MaxNanos
		os.ServerCalculationError = serverSummary.CalculationError
		if serverSummary.CalculationError != "" {
			metricsValid = false
			s.Limitations = append(s.Limitations, string(op)+" server: "+serverSummary.CalculationError)
		}
		s.Operations[string(op)] = os
		s.TotalScheduled += counts.scheduled
		s.TotalOffered += counts.offered
		s.TotalDispatched += counts.dispatched
		s.TotalStarted += counts.started
		s.TotalCompleted += counts.completed
		s.TotalGood += counts.good
		s.TotalFailed += counts.failed
		s.TotalErrors += counts.errors
		s.TotalTimeouts += counts.timeouts
		s.TotalContractErrors += counts.contract
	}
	if s.TotalScheduled > 0 {
		s.ErrorRatio = float64(s.TotalErrors) / float64(s.TotalScheduled)
	}
	s.GoodputPerSecond = float64(s.TotalGood) / elapsed
	s.WebSockets.ExpectedEvents = r.expectedWS
	if r.expectedWS > 0 {
		s.WebSockets.DeliveryRatio = float64(s.WebSockets.ReceivedEvents) / float64(r.expectedWS)
	}
	s.OfferedLoadMaintained = r.offeredLoadMaintained()
	s.Checks["offered_load_maintained"] = Evaluate(s.OfferedLoadMaintained, s.OfferedLoadMaintained, true)
	s.Checks["raw_samples_present"] = Evaluate(s.RawSamples.Included, s.RawSamples.Records, ">0")
	rawExact := r.raw.Err() == nil && r.evidenceErr == nil && s.RawSamples.Included &&
		s.RawSamples.Records == r.rawAttempts && len(s.RawSamples.SHA256) == 64
	s.Checks["raw_samples_exact"] = Evaluate(rawExact, s.RawSamples.Records, r.rawAttempts)
	webSocketRawExact := r.rawWS.Err() == nil && r.evidenceErr == nil && s.WebSockets.RawEvents.Records == r.rawWSAttempts &&
		len(s.WebSockets.RawEvents.SHA256) == 64 && (r.rawWSAttempts == 0 || s.WebSockets.RawEvents.Included)
	s.Checks["raw_websocket_exact"] = Evaluate(webSocketRawExact, s.WebSockets.RawEvents.Records, r.rawWSAttempts)
	s.Checks["metric_calculation"] = Evaluate(metricsValid, metricsValid, true)

	if r.cfg.Mode != ModeReference {
		for _, name := range []string{"namespace_read_p95", "total_error_ratio", "kernel_timing_complete", "websocket_connections", "websocket_delivery", "reference_identity"} {
			s.Checks[name] = NotEvaluated("smoke mode tests mechanics only; no performance claim is made")
		}
		s.Limitations = append(s.Limitations, "Synthetic/smoke measurements are not reference performance evidence.")
		return s
	}

	blockerReasons := applyReferenceEvidenceBlockers(s.Checks,
		referenceEvidenceBlocker{check: "same_run_memory", reason: "same-window load and idle memory evaluations are not attached"},
		referenceEvidenceBlocker{check: "disposable_warmup", reason: "five-minute disposable warm-up and metric-reset evidence is not attached"},
		referenceEvidenceBlocker{check: "operation_ordinal_coverage", reason: "independent observed ordinal, coordinate, and locale coverage evidence is not attached"},
		referenceEvidenceBlocker{check: "revision_aware_expected_state", reason: "atomic revision-vector expected-state evidence is not attached"},
		referenceEvidenceBlocker{check: "run_fresh_product_ulid", reason: "timestamp-valid cross-run ULID freshness verification is not attached"},
		referenceEvidenceBlocker{check: "websocket_scope_and_event_ids", reason: "authenticated granted-scope and committed event-ID correlation is not attached"},
	)
	s.Limitations = append(s.Limitations, blockerReasons...)
	ns := s.Operations[string(OperationNamespaceRead)]
	kernelComplete := sustainedKernelTimingComplete(ns)
	eligible := len(blockerReasons) == 0 && !identity.Synthetic && identityErr == nil && runErr == nil &&
		s.OfferedLoadMaintained && rawExact && webSocketRawExact && kernelComplete
	s.AcceptanceEligible = eligible
	if !eligible {
		s.Limitations = append(s.Limitations, "Reference acceptance is ineligible until real identity, offered load, raw artifacts, kernel timing, and all required independent evidence complete.")
	}
	s.Checks["namespace_read_p95"] = sustainedNamespaceP95Check(eligible, ns)
	s.Checks["total_error_ratio"] = acceptanceCheck(eligible, s.ErrorRatio < 0.001, s.ErrorRatio, "<0.001", eligible)
	s.Checks["kernel_timing_complete"] = acceptanceCheck(eligible, kernelComplete, ns.KernelTimingSamples, ns.LatencySamples, eligible)
	s.Checks["websocket_connections"] = acceptanceCheck(eligible, s.WebSockets.ConnectedClients == 100 && s.WebSockets.AuthorizedClients == 100 && s.WebSockets.ConnectionErrors == 0, s.WebSockets.ConnectedClients, 100, eligible)
	s.Checks["websocket_delivery"] = acceptanceCheck(eligible, r.expectedWS > 0 && webSocketHighWaterValid && webSocketRawExact && s.WebSockets.ReceivedEvents == r.expectedWS && s.WebSockets.SequenceGaps == 0 && s.WebSockets.DuplicateEvents == 0 && s.WebSockets.OutOfOrderEvents == 0 && s.WebSockets.ReceiveErrors == 0, s.WebSockets.ReceivedEvents, r.expectedWS, eligible)
	s.Checks["reference_identity"] = acceptanceCheck(eligible, !identity.Synthetic && identityErr == nil, identity.Backend, "real sqlite or postgres", eligible)
	finalizePerformanceStatus(&s)
	return s
}

func sustainedKernelTimingComplete(summary OperationSummary) bool {
	return summary.LatencySamples > 0 && summary.FallbackTimingSamples == 0 &&
		summary.KernelTimingSamples == summary.LatencySamples && len(summary.ServerLatencyNanos) == summary.LatencySamples &&
		len(summary.SortedServerLatencyNanos) == summary.LatencySamples && summary.ServerCalculationError == ""
}

func sustainedNamespaceP95Check(eligible bool, summary OperationSummary) Check {
	if !eligible || !sustainedKernelTimingComplete(summary) {
		return NotEvaluated("complete independent kernel-final-byte timing is required for the namespace-read p95 check")
	}
	return Evaluate(summary.ServerP95Nanos < 150*time.Millisecond.Nanoseconds(), summary.ServerP95Nanos, "<150ms server kernel-final-byte")
}

func acceptanceCheck(eligible, ok bool, actual, target any, evidenceAvailable bool) Check {
	if !eligible || !evidenceAvailable {
		return NotEvaluated("real reference evidence is incomplete")
	}
	return Evaluate(ok, actual, target)
}

func finalizePerformanceStatus(s *SustainedSummary) {
	s.PerformanceStatus = statusForChecks(s.Checks)
}

func (r *sustainedRunner) offeredLoadMaintained() bool {
	expectedIntervals := int(r.cfg.Duration / r.cfg.Interval)
	if len(r.intervals) != expectedIntervals {
		return false
	}
	for _, interval := range r.intervals {
		if interval.Scheduled != r.cfg.RequestsPerInterval || interval.Offered != interval.Scheduled ||
			interval.Dispatched+interval.SaturationFailures != interval.Offered || interval.Started != interval.Dispatched ||
			interval.Completed != interval.Scheduled || interval.Good+interval.Failed != interval.Completed ||
			interval.SaturationFailures != 0 {
			return false
		}
		if time.Duration(interval.MaxDispatchLagNanos) > r.cfg.MaxDispatchLag || time.Duration(interval.MaxStartLagNanos) > r.cfg.MaxDispatchLag {
			return false
		}
	}
	return true
}

// summarizeOperation delegates sorting, means, and nearest-rank selection to
// the shared metrics package.
func summarizeOperation(values []int64) OperationSummary {
	s := OperationSummary{LatencySamples: len(values), LatencyBasis: TimingClientObserved}
	if len(values) == 0 {
		return s
	}
	summary, err := metrics.SummarizeValues(values, 0.95)
	if err != nil {
		s.CalculationError = err.Error()
		return s
	}
	s.SortedLatencyNanos = summary.SortedSamples
	s.MeanNanos = summary.Mean
	s.MaxNanos = summary.Max
	s.P95Nanos = summary.PercentileValue
	s.P95NearestRank = summary.PercentileRank
	s.P50Nanos, _ = nearestRankSorted(summary.SortedSamples, 0.50)
	s.P99Nanos, _ = nearestRankSorted(summary.SortedSamples, 0.99)
	return s
}

func nearestRankSorted(sorted []int64, p float64) (int64, int) {
	rank, value, err := metrics.NearestRank(sorted, p)
	if err != nil {
		return 0, 0
	}
	return value, rank
}
