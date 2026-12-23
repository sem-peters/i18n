package smoke

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/sempeters/i18n/benchmark/dataset"
	"github.com/sempeters/i18n/benchmark/datasetadapter"
	"github.com/sempeters/i18n/benchmark/runner"
)

// LargeRequests adapts validated environment hashes and explicit smoke IDs to
// large-operation requests.
type LargeRequests struct {
	Requests *datasetadapter.Factory
	IDs      datasetadapter.IDGenerator
}

// NewLargeOperationRequest implements runner.LargeOperationRequestFactory.
func (f LargeRequests) NewLargeOperationRequest(ctx context.Context, operation runner.LargeOperation, run int) (runner.LargeOperationRequest, error) {
	base, err := f.Requests.NewRequest(ctx, runner.OperationFullEnvironmentRead, uint64(run-1))
	if err != nil {
		return runner.LargeOperationRequest{}, err
	}
	if f.IDs == nil {
		return runner.LargeOperationRequest{}, errors.New("smoke: large-operation ID generator is required")
	}
	id, err := f.IDs.NewID(uint64(run))
	if err != nil {
		return runner.LargeOperationRequest{}, err
	}
	return runner.LargeOperationRequest{
		Operation: operation, Run: run, Application: base.Application, Environment: base.Environment,
		ExpectedValues: base.ExpectedValueCount, InputSHA256: base.ExpectedPayloadSHA256, IdempotencyKey: id,
		Dataset: f.Requests.DatasetIdentity(),
	}, nil
}

// LargeAdapter is a file-backed smoke double. It measures real file operations
// but does not implement product copy/replace/translation semantics, a database,
// durable events, or backend compaction.
type LargeAdapter struct {
	generator *dataset.Generator
	root      string

	mu      sync.Mutex
	runs    map[int]*largeRun
	writeMu sync.Mutex
}

type largeRun struct {
	directory   string
	stagedPath  string
	currentPath string
	events      int64
}

// NewLargeAdapter constructs a file-backed synthetic adapter rooted at root.
func NewLargeAdapter(generator *dataset.Generator, root string) (*LargeAdapter, error) {
	if generator == nil || root == "" {
		return nil, errors.New("smoke: generator and large-adapter root are required")
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	return &LargeAdapter{generator: generator, root: root, runs: make(map[int]*largeRun)}, nil
}

// PrepareRun stages actual generated values as NDJSON in a new directory.
func (a *LargeAdapter) PrepareRun(ctx context.Context, request runner.LargeOperationRequest) (runner.LargeOperationPrepareEvidence, error) {
	started := time.Now()
	evidence := runner.LargeOperationPrepareEvidence{StartedAt: started, Synthetic: true}
	a.mu.Lock()
	if _, exists := a.runs[request.Run]; exists {
		a.mu.Unlock()
		return evidence, fmt.Errorf("smoke: large run %d already exists", request.Run)
	}
	a.mu.Unlock()
	directory := filepath.Join(a.root, fmt.Sprintf("run-%03d", request.Run))
	if err := os.Mkdir(directory, 0o750); err != nil {
		return evidence, err
	}
	run := &largeRun{directory: directory, stagedPath: filepath.Join(directory, "desired.ndjson"), currentPath: filepath.Join(directory, "current.db")}
	file, err := os.OpenFile(run.stagedPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return evidence, err
	}
	view, err := lookupEnvironment(a.generator, request.Application, request.Environment)
	if err != nil {
		_ = file.Close()
		return evidence, err
	}
	encoder := json.NewEncoder(file)
	var count int64
	err = view.Stream(ctx, dataset.SinkFunc(func(_ context.Context, value dataset.Value) error {
		if count >= request.ExpectedValues {
			return errSmokeStaged
		}
		if err := encoder.Encode(value); err != nil {
			return err
		}
		count++
		if count == request.ExpectedValues {
			return errSmokeStaged
		}
		return nil
	}))
	if !errors.Is(err, errSmokeStaged) && err != nil {
		_ = file.Close()
		return evidence, err
	}
	if err := file.Close(); err != nil {
		return evidence, err
	}
	evidence.EndedAt = time.Now()
	evidence.InitialStateRestored = true
	evidence.OperationInputStaged = count == request.ExpectedValues
	evidence.StagedValueCount = count
	evidence.Evidence = "new smoke directory and actual NDJSON staging file; not product storage"
	if !evidence.OperationInputStaged {
		return evidence, fmt.Errorf("smoke: staged %d values, want %d", count, request.ExpectedValues)
	}
	a.mu.Lock()
	a.runs[request.Run] = run
	a.mu.Unlock()
	return evidence, nil
}

var errSmokeStaged = errors.New("smoke: requested staged value count reached")

// Apply copies the staged file while measuring actual wall and mutex intervals.
func (a *LargeAdapter) Apply(ctx context.Context, request runner.LargeOperationRequest) (ret runner.LargeOperationApplyResult, retErr error) {
	started := time.Now()
	result := runner.LargeOperationApplyResult{StartedAt: started, Synthetic: true}
	run, err := a.run(request.Run)
	if err != nil {
		return result, err
	}
	input, err := os.Open(run.stagedPath)
	if err != nil {
		return result, err
	}
	defer func() { retErr = errors.Join(retErr, input.Close()) }()
	temporaryPath := run.currentPath + ".tmp"
	output, err := os.OpenFile(temporaryPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return result, err
	}
	lockStarted := time.Now()
	a.writeMu.Lock()
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	a.writeMu.Unlock()
	lockNanos := time.Since(lockStarted).Nanoseconds()
	result.WriteLockNanos = &lockNanos
	result.WriteLockBasis = "smoke-double-mutex-around-file-copy"
	if copyErr != nil || closeErr != nil {
		return result, errors.Join(copyErr, closeErr)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := os.Rename(temporaryPath, run.currentPath); err != nil {
		return result, err
	}
	ended := time.Now()
	wallNanos := ended.Sub(started).Nanoseconds()
	result.ApplyWallNanos = &wallNanos
	result.ApplyWallBasis = "smoke-double-file-apply-wall"
	result.StartedAt = started
	result.EndedAt = ended
	stagedInfo, err := os.Stat(run.stagedPath)
	if err != nil {
		return result, err
	}
	currentInfo, err := os.Stat(run.currentPath)
	if err != nil {
		return result, err
	}
	temporaryBytes := stagedInfo.Size() + currentInfo.Size()
	result.TemporaryStoragePeakBytes = &temporaryBytes
	result.TemporaryStorageBasis = "smoke-double-staged-plus-current-file-bytes"
	result.Committed = true
	a.mu.Lock()
	run.events++ // Deliberately non-durable and post-rename.
	a.mu.Unlock()
	return result, nil
}

// VerifyAtomicity compares actual staged/current hashes and counts. It does not
// prove product transaction atomicity or rollback behavior.
func (a *LargeAdapter) VerifyAtomicity(_ context.Context, request runner.LargeOperationRequest) (runner.AtomicityEvidence, error) {
	run, err := a.run(request.Run)
	if err != nil {
		return runner.AtomicityEvidence{}, err
	}
	stagedHash, stagedCount, err := hashAndCount(run.stagedPath)
	if err != nil {
		return runner.AtomicityEvidence{}, err
	}
	currentHash, currentCount, err := hashAndCount(run.currentPath)
	if err != nil {
		return runner.AtomicityEvidence{}, err
	}
	verified := stagedHash == currentHash && stagedCount == request.ExpectedValues && currentCount == request.ExpectedValues
	return runner.AtomicityEvidence{
		Verified: verified, Synthetic: true,
		Method: fmt.Sprintf("smoke-double-file-hash-and-count staged=%s/%d current=%s/%d; not a product transaction test", stagedHash, stagedCount, currentHash, currentCount),
	}, nil
}

// DurablePostCommitEventCount reports the actual non-durable smoke counter.
func (a *LargeAdapter) DurablePostCommitEventCount(_ context.Context, request runner.LargeOperationRequest) (runner.EventEvidence, error) {
	a.mu.Lock()
	run := a.runs[request.Run]
	if run == nil {
		a.mu.Unlock()
		return runner.EventEvidence{}, fmt.Errorf("smoke: unknown run %d", request.Run)
	}
	count := run.events
	a.mu.Unlock()
	return runner.EventEvidence{
		Count: count, Durable: false, PostCommit: count > 0, Synthetic: true,
		Method: "non-durable in-memory post-rename counter; product transactional outbox required",
	}, nil
}

// Compact performs an explicit smoke file rewrite, not backend compaction.
func (a *LargeAdapter) Compact(_ context.Context, request runner.LargeOperationRequest) (ret runner.CompactionEvidence, retErr error) {
	run, err := a.run(request.Run)
	if err != nil {
		return runner.CompactionEvidence{}, err
	}
	input, err := os.Open(run.currentPath)
	if err != nil {
		return runner.CompactionEvidence{}, err
	}
	defer func() { retErr = errors.Join(retErr, input.Close()) }()
	compactedPath := filepath.Join(run.directory, "compacted.db")
	output, err := os.OpenFile(compactedPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return runner.CompactionEvidence{}, err
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil || closeErr != nil {
		return runner.CompactionEvidence{}, errors.Join(copyErr, closeErr)
	}
	info, err := os.Stat(compactedPath)
	if err != nil {
		return runner.CompactionEvidence{}, err
	}
	size := info.Size()
	return runner.CompactionEvidence{
		Completed: true, PostCompactionDatabaseSizeBytes: &size, Synthetic: true,
		Procedure: "smoke-double current.db to compacted.db file copy; NOT SQLite VACUUM or PostgreSQL compaction",
	}, nil
}

// FreshDesiredStateDatabaseSize loads a separate fresh smoke file from the
// staged desired state and returns its actual size.
func (a *LargeAdapter) FreshDesiredStateDatabaseSize(_ context.Context, request runner.LargeOperationRequest) (ret runner.DatabaseSizeEvidence, retErr error) {
	run, err := a.run(request.Run)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	input, err := os.Open(run.stagedPath)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	defer func() { retErr = errors.Join(retErr, input.Close()) }()
	freshPath := filepath.Join(run.directory, "fresh.db")
	output, err := os.OpenFile(freshPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil || closeErr != nil {
		return runner.DatabaseSizeEvidence{}, errors.Join(copyErr, closeErr)
	}
	freshHash, freshCount, err := hashAndCount(freshPath)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	stagedHash, stagedCount, err := hashAndCount(run.stagedPath)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	info, err := os.Stat(freshPath)
	if err != nil {
		return runner.DatabaseSizeEvidence{}, err
	}
	size := info.Size()
	return runner.DatabaseSizeEvidence{
		FreshlyLoaded: true, DesiredStateVerified: freshHash == stagedHash && freshCount == stagedCount,
		SizeBytes: &size, Synthetic: true,
		Method: fmt.Sprintf("smoke-double fresh file load sha256=%s values=%d; not a database", freshHash, freshCount),
	}, nil
}

func (a *LargeAdapter) run(id int) (*largeRun, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	run := a.runs[id]
	if run == nil {
		return nil, fmt.Errorf("smoke: unknown large run %d", id)
	}
	return run, nil
}

func lookupEnvironment(generator *dataset.Generator, application, environment string) (dataset.EnvironmentView, error) {
	shape := generator.Shape()
	for applicationIndex := 0; applicationIndex < shape.Applications; applicationIndex++ {
		if shape.ApplicationSlug(applicationIndex) != application {
			continue
		}
		for environmentIndex := 0; environmentIndex < shape.Environments; environmentIndex++ {
			if shape.EnvironmentSlug(environmentIndex) == environment {
				return generator.Environment(applicationIndex, environmentIndex)
			}
		}
	}
	return dataset.EnvironmentView{}, fmt.Errorf("smoke: environment scope %q/%q not found", application, environment)
}

func hashAndCount(path string) (retHash string, retCount int64, retErr error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	hash := sha256.New()
	reader := bufio.NewReader(file)
	var count int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			count++
			if _, err := hash.Write(line); err != nil {
				return "", 0, err
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return "", 0, readErr
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), count, nil
}
