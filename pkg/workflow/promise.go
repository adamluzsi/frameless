package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"go.llib.dev/frameless/internal/errorkitlite"
	"go.llib.dev/frameless/pkg/enum"
	"go.llib.dev/frameless/pkg/errorkit"
	"go.llib.dev/frameless/pkg/reflectkit"
	"go.llib.dev/frameless/port/crud"
)

// Promises lets a participant pause until an operation completes without blocking a worker.
// The participant calls Make and returns the result of a [Promise] method.
// The application calls Resolve or Reject to settle the promise.
type Promises struct {
	Repository PromiseRepository
	// Runtime [optional] is used to synchronise Promise updates with the processes they originate from,
	// and also to awake sleeping process in case a Promise come to its conclusion.
	Runtime *Runtime
}

// PromiseID identifies one interaction, not a process or a delivery attempt.
type PromiseID string

// PromiseState is the durable state of one operation.
type PromiseState string

const (
	PromisePending  PromiseState = "pending"
	PromiseResolved PromiseState = "resolved"
	PromiseRejected PromiseState = "rejected"
)

var _ = enum.Register[PromiseState](
	PromisePending,
	PromiseResolved,
	PromiseRejected,
)

// Promise is a snapshot of an operation, not an Event in the workflow history.
// State distinguishes a resolved empty tuple from a rejection with an empty
// message. Reading a promise never waits or polls the repository.
type Promise struct {
	ID        PromiseID `ext:"id"`
	ProcessID ProcessID
	State     PromiseState
	Result    []any
	Error     string
}

// PromiseRepository retains promises and their outcomes across executions.
// Writes must preserve the supplied ID and be immediately visible to readers.
// See wfcontract.PromiseRepository.
type PromiseRepository interface {
	crud.Creator[Promise]
	crud.ByIDFinder[Promise, PromiseID]
	crud.Updater[Promise]
}

// Make creates a promise or loads the existing one for this process and path.
// It returns an error if setup, persistence or dispatch fails. Pending and
// rejected promises are valid snapshots, not errors from Make.
//
// After checking the error, use [Promise.Err] or a result method such as
// [Promise.Result1]. Return [Halt] unwrapped while pending so the runtime
// pauses without recording a successful call.
//
// Capture participant inputs in start; Make neither stores nor compares them.
// Dispatch without waiting for completion, or pass nil to skip dispatch.
// Commit the promise before sending and deduplicate by [PromiseID]: a failed
// workflow commit can repeat start.
func (p Promises) Make(ctx context.Context, start func(context.Context, PromiseID) error) (Promise, error) {
	pid, err := GetProcessID(ctx)
	if err != nil {
		return Promise{}, err
	}
	if pid == (ProcessID{}) {
		return Promise{}, ErrZeroProcessID.F("workflow.Promises#Make")
	}
	if p.Repository == nil {
		return Promise{}, ErrFatal.F("missing workflow.Promises.Repository")
	}

	// Runtime.Execute holds the process lock throughout the call.
	id := promiseID(pid, CurrentPath(ctx))
	promise, found, err := p.Repository.FindByID(ctx, id)
	if err != nil {
		return Promise{}, err
	}
	if !found {
		promise = Promise{ID: id, ProcessID: pid, State: PromisePending}
		if err := p.Repository.Create(ctx, &promise); err != nil {
			return Promise{}, err
		}
	} else if promise.ProcessID != pid {
		return Promise{}, ErrFatal.F("promise %q belongs to a different process", id)
	}

	if promise.State == PromisePending && start != nil {
		// Halt leaves the participant unrecorded, but commits a successful dispatch.
		// Keep the original participant ID so replay recognises earlier dispatches.
		err := Execute{}.ExecuteWith(ctx, pid, "workflow:external:dispatch", func(ctx context.Context, _ ProcessID) error {
			if err := start(ctx, id); err != nil {
				return err
			}
			// Only a fresh dispatch can have completed inline under this lock.
			var err error
			promise, err = p.lookup(ctx, id)
			return err
		})
		if err != nil {
			return Promise{}, err
		}
	}
	promise.Result = reflectkit.CloneT(promise.Result)
	return promise, nil
}

// The original prefix and encoding are part of the persisted identity.
// Like Path.Equal, this uses names only;
// length prefixes distinguish a single "a/b" segment from "a" followed by "b".
func promiseID(pid ProcessID, path Path) PromiseID {
	h := sha256.New()
	h.Write([]byte("workflow:external:v1"))
	h.Write(pid[:])
	for _, scope := range path {
		fmt.Fprintf(h, "%d:%s", len(scope.Name), scope.Name)
	}
	return PromiseID(hex.EncodeToString(h.Sum(nil)))
}

// ErrPromiseAlreadySettled means a different terminal result was already saved.
const ErrPromiseAlreadySettled errorkitlite.Error = "promise already settled with a different outcome"

// ErrPromiseRejected reports a terminal failure saved by Reject. Retrying the
// participant cannot change the stored outcome, so it matches ErrFatal.
type ErrPromiseRejected struct {
	ID      PromiseID
	Message string
}

func (err ErrPromiseRejected) Error() string {
	return fmt.Sprintf("promise %q rejected: %s", err.ID, err.Message)
}

func (err ErrPromiseRejected) Unwrap() error { return ErrFatal }

// Resolve saves the output tuple. An unknown ID returns crud.ErrNotFound;
// a conflicting outcome returns [ErrPromiseAlreadySettled].
//
// If Runtime is set, Resolve also schedules the owning process. Call it outside
// an application transaction so the update commits before scheduling. Retry the
// same delivery on [ErrAlreadyRunningProcess] or an operational error. An
// identical result repeats scheduling, not the update.
func (p Promises) Resolve(ctx context.Context, id PromiseID, output ...any) error {
	if len(output) == 0 {
		output = nil
	}
	return p.settle(ctx, Promise{ID: id, State: PromiseResolved, Result: output})
}

// Reject records a terminal failure with the same optional scheduling as [Promises.Resolve].
// Only the message is persisted. Use Resolve for an expected business outcome
// and return transient dispatch errors directly from start instead.
func (p Promises) Reject(ctx context.Context, id PromiseID, cause error) error {
	if cause == nil {
		return ErrFatal.F("workflow.Promises#Reject requires a non-nil cause")
	}
	return p.settle(ctx, Promise{ID: id, State: PromiseRejected, Error: cause.Error()})
}

func (p Promises) settle(ctx context.Context, settled Promise) error {
	if p.Repository == nil {
		return ErrFatal.F("missing workflow.Promises.Repository")
	}
	promise, err := p.lookup(ctx, settled.ID)
	if err != nil {
		return err
	}
	settled.ProcessID = promise.ProcessID
	if p.Runtime == nil {
		return p.record(ctx, promise, settled)
	}
	if err := p.recordUnderLock(ctx, settled); err != nil {
		return err
	}
	return p.Runtime.Schedule(ctx, promise.ProcessID)
}

func (p Promises) recordUnderLock(ctx context.Context, settled Promise) (rErr error) {
	ctx, acquired, unlock, err := p.Runtime.tryLock(ctx, settled.ProcessID)
	if err != nil {
		return err
	}
	if !acquired {
		return ErrAlreadyRunningProcess.F("%v", settled.ProcessID)
	}
	defer errorkit.Finish(&rErr, unlock)

	// The first read only located the lock. Another reply may have won it.
	promise, err := p.lookup(ctx, settled.ID)
	if err != nil {
		return err
	}
	if promise.ProcessID != settled.ProcessID {
		return ErrFatal.F("promise %q changed process", settled.ID)
	}
	return p.record(ctx, promise, settled)
}

func (p Promises) record(ctx context.Context, current, settled Promise) error {
	switch current.State {
	case PromisePending:
		settled.Result = reflectkit.CloneT(settled.Result)
		return p.Repository.Update(ctx, &settled)
	case PromiseResolved, PromiseRejected:
		if !reflectkit.Equal(current, settled) {
			return ErrPromiseAlreadySettled.F("%q", current.ID)
		}
		return nil
	default:
		return current.Err()
	}
}

func (p Promises) lookup(ctx context.Context, id PromiseID) (Promise, error) {
	promise, found, err := p.Repository.FindByID(ctx, id)
	if err == nil && !found {
		return promise, crud.ErrNotFound.F("promise %q", id)
	}
	return promise, err
}
