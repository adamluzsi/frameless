# Build a workflow while it runs

Bind the **decision to make**, not every step it might produce. A routing
participant reads live state when it runs, builds a `workflow.Definition` and
returns it **directly as its trailing `error`**. `Definition` embeds `error`;
the runtime treats this return as success and runs the plan before continuing
with the next step. Don't wrap it, call `Execute` on it yourself, or pass it
through an `Output` variable.

Use `workflow.If` when both branches are already known. Here we don't even
know which articles will be in the batch at bind time. Each article may need
review, and publication can add another step based on a decision made **after**
review.

## Run a batch, suspend, then change the live state

Run this as `main.go` with `go run main.go` in a module that imports frameless.
The slice and maps stand in for live editorial queries. Only the registered
functions read them; the returned plans contain plain data.

```go
package main

import (
	"context"
	"errors"
	"fmt"

	"go.llib.dev/frameless/adapter/memory"
	"go.llib.dev/frameless/pkg/workflow"
)

type article struct {
	id          string
	needsReview bool
}

func articleStep(id workflow.ParticipantID) workflow.Execute {
	return workflow.Execute{Participant: id, Input: []workflow.VarName{"article"}}
}

func main() {
	ctx := context.Background()
	var pending []article
	approved := map[string]bool{}
	featured := map[string]bool{}

	rt := workflow.Runtime{
		Events: &memory.WorkflowEventRepository{},
		Locks:  &memory.WorkflowProcessLocks{},
		Participants: workflow.Participants{
			"plan-batch": func(ctx context.Context) error {
				fmt.Println("planning batch")
				plan := workflow.Sequence{}
				for _, a := range pending {
					plan = append(plan, workflow.SetVar{Name: "article", Value: a.id})
					if a.needsReview {
						plan = append(plan, articleStep("await-review"))
					}
					plan = append(plan, articleStep("publish"))
				}
				return plan
			},
			"await-review": func(ctx context.Context, id string) error {
				fmt.Println("approved", id, approved[id])
				if !approved[id] {
					return workflow.Suspend{}
				}
				return nil
			},
			"publish": func(ctx context.Context, id string) error {
				fmt.Println("publish", id)
				if featured[id] {
					return articleStep("feature")
				}
				return nil
			},
			"feature": func(ctx context.Context, id string) error {
				fmt.Println("feature", id)
				return nil
			},
			"finish-batch": func(ctx context.Context) error {
				fmt.Println("batch complete")
				return nil
			},
		},
	}

	pid, err := workflow.MakeProcessID()
	if err != nil {
		panic(err)
	}
	root := workflow.Sequence{
		workflow.Execute{Participant: "plan-batch"},
		workflow.Execute{Participant: "finish-batch"},
	}
	if err := rt.Bind(ctx, pid, root); err != nil {
		panic(err)
	}

	pending = []article{{id: "intro"}, {id: "interview", needsReview: true}}
	if err := rt.Execute(ctx, pid); !errors.Is(err, workflow.Suspend{}) {
		panic(fmt.Sprintf("expected to pause for review, got %v", err))
	}

	// Inspect the committed plan while the batch is still unfinished.
	for event, err := range rt.Events.FindByProcessID(ctx, pid) {
		if err != nil {
			panic(err)
		}
		if call, ok := event.(workflow.EventParticipant); ok && call.Definition != nil {
			fmt.Printf("recorded %s: %T\n", call.ParticipantID, call.Definition)
		}
	}

	pending = []article{{id: "news"}}
	approved["interview"] = true
	featured["interview"] = true
	if err := rt.Execute(ctx, pid); err != nil {
		panic(err)
	}
}
```

```text
planning batch
publish intro
approved interview false
recorded plan-batch: workflow.Sequence
approved interview true
publish interview
feature interview
batch complete
```

## Which decisions survive replay?

- **Batch membership is recorded.** `EventUseDefinition` still holds the two
  root steps. The `plan-batch` call's `EventParticipant.Definition` holds the
  generated sequence, including the article IDs. On the second `Execute` with
  the same `pid`, the runtime walks that sequence under the original path.
  It neither reads `pending` again nor republishes `intro`. `news` belongs to
  a later batch.
- **Readiness is checked again.** `Suspend{}` left no successful `await-review`
  call. That participant sees the new approval. With [background scheduling](scheduled-workflow.md),
  the worker makes the next attempt for you.
- **New steps can still make new decisions.** The first `publish` of `interview`
  sees the new feature flag and returns another definition, this time a single
  `Execute`. The runtime records it on that call and runs `feature` before
  `finish-batch`. To plan again, put a planner at a new step or loop iteration;
  replaying a committed decision is not a request to reconsider it.

Returning a plan extends one step. `workflow.Replace` instead starts a new root
binding. Neither requires editing history.

The memory repository demonstrates replay, not crash recovery. A durable event
repository must round-trip the returned definitions too (`wfjson.NewCodec()`
knows these built-ins). The planner and its follow-up share an event transaction:
suspension preserves progress on commit, but an ordinary nested failure can roll
back newly recorded calls. Make real publication idempotent, for example by
article ID and revision, since an external effect can outlive a failed commit.
