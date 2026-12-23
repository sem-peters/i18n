package memory

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// Phase identifies the sampling policy that produced a raw sample.
type Phase string

const (
	PhaseLoad Phase = "load"
	PhaseIdle Phase = "idle"
)

// Provenance states whether evidence came from real cgroup measurements or a
// synthetic test double. Mixed and missing are used by evaluation reports when
// a collection does not have one consistent measurement source.
type Provenance string

const (
	ProvenanceActual    Provenance = "actual"
	ProvenanceSynthetic Provenance = "synthetic"
	ProvenanceMixed     Provenance = "mixed"
	ProvenanceMissing   Provenance = "missing"
)

// ComponentSample is the raw JSON evidence for one named cgroup. Bytes is null
// when the component could not be measured; zero is therefore distinct from a
// missing measurement.
type ComponentSample struct {
	Component  string  `json:"component"`
	CgroupPath string  `json:"cgroup_path"`
	Bytes      *uint64 `json:"bytes"`
	Error      string  `json:"error,omitempty"`
}

// Sample is one timestamped combined measurement. TotalBytes is null if any
// component is missing, a reader response is invalid, or the sum overflows.
// ScheduledFor records the policy slot; Timestamp records the actual completion
// time so scheduler and reader delays remain visible.
type Sample struct {
	Timestamp    time.Time         `json:"timestamp"`
	ScheduledFor time.Time         `json:"scheduled_for"`
	Phase        Phase             `json:"phase"`
	Provenance   Provenance        `json:"provenance"`
	Components   []ComponentSample `json:"components"`
	TotalBytes   *uint64           `json:"total_bytes"`
	Error        string            `json:"error,omitempty"`
}

// Sampler reads disjoint application and database boundaries. Reader failures
// are represented in raw samples rather than silently omitted.
type Sampler struct {
	reader     Reader
	clock      Clock
	boundaries []Boundary
	provenance Provenance
}

// NewSampler constructs a sampler. provenance must be actual only for real
// application/database cgroup measurements; all fake-reader tests must use
// synthetic. Evaluation refuses to certify synthetic evidence.
func NewSampler(reader Reader, clock Clock, boundaries []Boundary, provenance Provenance) (*Sampler, error) {
	if nilInterface(reader) {
		return nil, fmt.Errorf("memory: reader is nil")
	}
	if nilInterface(clock) {
		return nil, fmt.Errorf("memory: clock is nil")
	}
	if err := validateApplicationDatabaseBoundaries(boundaries); err != nil {
		return nil, err
	}
	if provenance != ProvenanceActual && provenance != ProvenanceSynthetic {
		return nil, fmt.Errorf("memory: invalid sample provenance %q", provenance)
	}
	return &Sampler{
		reader:     reader,
		clock:      clock,
		boundaries: cloneBoundaries(boundaries),
		provenance: provenance,
	}, nil
}

// NewCgroupSampler constructs an actual-evidence sampler over explicit
// application and database cgroup v2 directories.
func NewCgroupSampler(clock Clock, applicationPath, databasePath string) (*Sampler, error) {
	boundaries, err := ApplicationDatabaseBoundaries(applicationPath, databasePath)
	if err != nil {
		return nil, err
	}
	return NewSampler(NewCgroupReader(), clock, boundaries, ProvenanceActual)
}

// Boundaries returns an independent copy of the configured named boundaries.
func (s *Sampler) Boundaries() []Boundary {
	return cloneBoundaries(s.boundaries)
}

// TakeSample takes one immediate raw sample in phase. Its scheduled slot is
// the current clock time and its timestamp records completion after the read.
// Reader errors are embedded in the returned Sample; the Go error is reserved
// for invalid calls.
func (s *Sampler) TakeSample(ctx context.Context, phase Phase) (Sample, error) {
	if err := validateSampleCall(ctx, phase); err != nil {
		return Sample{}, err
	}
	scheduled := s.clock.Now().UTC()
	return s.takeSampleAt(ctx, phase, scheduled), nil
}

func (s *Sampler) takeSampleAt(ctx context.Context, phase Phase, scheduled time.Time) Sample {
	scheduled = scheduled.UTC()
	reading, readErr := s.reader.Read(ctx, cloneBoundaries(s.boundaries))
	sample := Sample{
		ScheduledFor: scheduled,
		Phase:        phase,
		Provenance:   s.provenance,
		Components:   make([]ComponentSample, 0, len(s.boundaries)),
	}
	if readErr != nil {
		addSampleError(&sample, readErr.Error())
	}

	counts := make(map[string]int, len(s.boundaries))
	for _, component := range reading.Components {
		raw := ComponentSample{Component: component.Component, CgroupPath: component.CgroupPath}
		if raw.CgroupPath == "" {
			raw.CgroupPath = s.configuredPath(component.Component)
		}
		if component.Err != nil {
			raw.Error = component.Err.Error()
			addSampleError(&sample, fmt.Sprintf("%s: %v", component.Component, component.Err))
		} else {
			value := component.Bytes
			raw.Bytes = &value
		}
		sample.Components = append(sample.Components, raw)
		counts[component.Component]++
	}

	for _, boundary := range s.boundaries {
		if counts[boundary.Component] == 0 {
			message := "component missing from reader response"
			if readErr != nil {
				message = readErr.Error()
			}
			sample.Components = append(sample.Components, ComponentSample{
				Component:  boundary.Component,
				CgroupPath: boundary.CgroupPath,
				Error:      message,
			})
			addSampleError(&sample, boundary.Component+": "+message)
		}
	}
	if readErr == nil {
		if len(reading.Components) != len(s.boundaries) {
			addSampleError(&sample, fmt.Sprintf("reader returned %d components, want %d", len(reading.Components), len(s.boundaries)))
		}
		for _, boundary := range s.boundaries {
			if counts[boundary.Component] != 1 {
				addSampleError(&sample, fmt.Sprintf("reader returned component %q %d times, want exactly once", boundary.Component, counts[boundary.Component]))
			}
		}
		for component := range counts {
			if component != ComponentApplication && component != ComponentDatabase {
				addSampleError(&sample, fmt.Sprintf("reader returned unexpected component %q", component))
			}
		}
	}

	if sample.Error == "" && len(sample.Components) == len(s.boundaries) {
		var total uint64
		complete := true
		for _, component := range sample.Components {
			if component.Bytes == nil || component.Error != "" {
				complete = false
				break
			}
			if ^uint64(0)-total < *component.Bytes {
				addSampleError(&sample, "combined memory total overflows uint64")
				complete = false
				break
			}
			total += *component.Bytes
		}
		if complete {
			sample.TotalBytes = uint64Pointer(total)
		}
	}

	sample.Timestamp = s.clock.Now().UTC()
	if sample.Timestamp.IsZero() {
		addSampleError(&sample, "clock returned a zero timestamp")
	}
	return sample
}

func (s *Sampler) configuredPath(component string) string {
	for _, boundary := range s.boundaries {
		if boundary.Component == component {
			return boundary.CgroupPath
		}
	}
	return ""
}

func validateSampleCall(ctx context.Context, phase Phase) error {
	if nilInterface(ctx) {
		return fmt.Errorf("memory: context is nil")
	}
	if phase != PhaseLoad && phase != PhaseIdle {
		return fmt.Errorf("memory: invalid sample phase %q", phase)
	}
	return nil
}

func addSampleError(sample *Sample, message string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	if sample.Error == "" {
		sample.Error = message
		return
	}
	if !strings.Contains(sample.Error, message) {
		sample.Error += "; " + message
	}
}

func uint64Pointer(value uint64) *uint64 {
	return &value
}

func nilInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}
