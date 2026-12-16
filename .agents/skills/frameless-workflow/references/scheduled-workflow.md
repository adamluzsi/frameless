# Schedule a greeting and resume after suspension

Run this as `main.go` with `go run main.go` in a module that imports frameless.
The printer is unavailable on the first check. The participant yields to the
scheduler instead of sleeping or looping inside the worker.

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"go.llib.dev/frameless/adapter/memory"
	"go.llib.dev/frameless/pkg/resilience"
	"go.llib.dev/frameless/pkg/synckit"
	"go.llib.dev/frameless/pkg/workflow"
)

func main() {
	ctx := context.Background()
	var checks atomic.Int64
	checkPrinter := func(ctx context.Context) (bool, error) {
		return checks.Add(1) > 1, nil // stand-in for a live readiness probe
	}

	rt := workflow.Runtime{
		Events:        &memory.WorkflowEventRepository{},
		Locks:         &memory.WorkflowProcessLocks{},
		Queue:         &memory.WorkflowQueue{},
		Notifications: &memory.WorkflowNotificationBroadcast{},
		WaitTime:      100 * time.Millisecond, // short requeue delay for the demo
		Participants: workflow.Participants{
			"greeter": func(ctx context.Context, name string) (string, error) {
				return "Hello, " + name, nil
			},
			"wait-for-printer": func(ctx context.Context) error {
				ready, err := checkPrinter(ctx)
				if err != nil {
					return err
				}
				if !ready {
					return workflow.Suspend{}
				}
				return nil
			},
			"println": func(ctx context.Context, v ...any) error {
				_, err := fmt.Println(v...)
				return err
			},
		},
	}
	def := workflow.Sequence{
		workflow.SetVar{Name: "name", Value: "Alessio"},
		workflow.Execute{
			Participant: "greeter",
			Input:       []workflow.VarName{"name"},
			Output:      []workflow.VarName{"greeting"},
		},
		workflow.Execute{Participant: "wait-for-printer"},
		workflow.Execute{Participant: "println", Input: []workflow.VarName{"greeting"}},
	}

	pid, err := workflow.MakeProcessID()
	if err != nil {
		panic(err)
	}
	if err := rt.Bind(ctx, pid, def); err != nil {
		panic(err)
	}

	var workers synckit.Group
	workers.Go(ctx, rt.Run)
	defer func() {
		workers.Cancel()
		if err := workers.Wait(); err != nil && !errors.Is(err, context.Canceled) {
			panic(err)
		}
	}()

	if err := rt.Schedule(ctx, pid); err != nil {
		panic(err)
	}

	// Only this short-lived demo needs to keep main alive until the outcome.
	poll := resilience.FixedDelay{Delay: 20 * time.Millisecond, Timeout: 5 * time.Second}
	for range resilience.Retries(ctx, poll) {
		finished, err := workflow.IsFinished(ctx, rt.Events, pid)
		if err != nil {
			panic(err)
		}
		if finished {
			return
		}
	}
	panic("workflow did not finish within the polling budget")
}
```

```text
Hello, Alessio
```

- `Input` and `Output` are positional. The string returned by `greeter` becomes
  `greeting`, then the first variadic argument to `println`.
- `Schedule` queues work, not a promise of completion. `Run` requeues the same
  process after `WaitTime` on an unwrapped `Suspend{}`. The recorded greeting is
  reused; only the readiness probe has to run again before printing. Keep work
  before suspension safe to repeat. A failed probe returns its error, not a
  “not ready” signal.
- `IsFinished` checks for completion **or** termination in one history read.
  Use `IsCompleted` or `IsTerminated` to distinguish them. Polling observes the
  process; it doesn't drive it. In a service, keep `Run` alive for the lifetime
  of the worker and return the process ID to the caller after scheduling.
- For synchronous execution, replace the worker, scheduling and polling block
  with `rt.Execute(ctx, pid)`. It returns `workflow.Suspend{}` to the caller;
  execute the **same ID** again when ready. See [dynamic workflows](dynamic-workflows.md)
  for a runnable example. Reuse that ID on ambiguous bind or schedule retries too.

## Beyond the demo

The `adapter/memory` ports do not survive a restart. `adapter/postgresql`
provides all four workflow ports. For another backend, use the corresponding
`pkg/workflow/wfcontract` suite as executable feedback while implementing each
adapter: `EventRepository` for `Events`, `ProcessLocks` for `Locks`, `Queue`
for `Queue`, and `NotificationBroadcast` for `Notifications`. A durable event
log records successful calls, not exactly-once external effects; make real
print or delivery requests safe to retry.
