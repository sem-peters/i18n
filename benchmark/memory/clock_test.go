package memory

import (
	"testing"
	"time"
)

func TestRealClockAdapterWithoutSleeping(t *testing.T) {
	clock := RealClock{}
	if clock.Now().IsZero() {
		t.Fatal("RealClock.Now() returned zero time")
	}
	timer := clock.NewTimer(time.Hour)
	if timer.C() == nil {
		t.Fatal("RealClock.NewTimer() returned a nil channel")
	}
	// Stop the long timer immediately; this test never waits for it to fire.
	timer.Stop()
}

func TestNewCgroupSamplerDeclaresActualEvidenceWithoutReadingHardware(t *testing.T) {
	sampler, err := NewCgroupSampler(newManualClock(testStart), "/cgroup/application", "/cgroup/database")
	if err != nil {
		t.Fatalf("NewCgroupSampler() error = %v", err)
	}
	// Constructor behavior only: no sample is taken and no hardware result is
	// claimed by this unit test.
	if sampler.provenance != ProvenanceActual {
		t.Fatalf("provenance = %q, want actual", sampler.provenance)
	}
	if _, err := NewCgroupSampler(nil, "/cgroup/application", "/cgroup/database"); err == nil {
		t.Error("NewCgroupSampler accepted a nil clock")
	}
	if _, err := NewCgroupSampler(newManualClock(testStart), "relative", "/cgroup/database"); err == nil {
		t.Error("NewCgroupSampler accepted a relative cgroup path")
	}
}
