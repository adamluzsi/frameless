# Asynchronous completion with promises

A `myapp` workflow asks a question. The answer might be ready at the terminal
now, arrive by email next week, or never come. **Return `workflow.Halt{}`
instead of waiting inside the participant.** A reply can resume the same
process on a different machine, even if every worker stopped in the meantime.

Use an ordinary [`workflow.Execute`](./participant.md). The application owns
questions, channels and replies. The workflow remembers completed calls. No
new definition, event type or runtime dependency is needed.

## 1. Make a promise and settle it later

A `workflow.Promise` represents the eventual outcome of one operation. A
participant makes it, and a callback resolves it with values or rejects it
with an error. Neither side needs to stay alive waiting for the other.

Share one [`workflow.Promises`](../promise.go) across participants with
different Go signatures. Given a configured `rt` (`*workflow.Runtime`), an
application-owned `workflow.PromiseRepository` called `repo`, and the
application's `send` function:

```go
promises := workflow.Promises{Runtime: rt, Repository: repo}
ask := func(ctx context.Context, question string) (string, error) {
    promise, err := promises.Make(ctx, func(ctx context.Context, id workflow.PromiseID) error {
        return send(ctx, id, question)
    })
    if err != nil {
        return "", err
    }
    return promise.Result1[string]()
}
rt.Participants = workflow.Participants{"myapp:ask": ask}

step := workflow.Execute{
    Participant: "myapp:ask",
    Input:       []workflow.VarName{"question"},
    Output:      []workflow.VarName{"reply"},
}
```

After authenticating and validating a callback, use its own context:

```go
return promises.Resolve(ctx, workflow.PromiseID(id), answer)
```

`Make` returns `(workflow.Promise, error)`. Check the error first: it reports
problems with the process context, storage or dispatch. A pending or rejected
promise is a valid [snapshot](../promise.go), so `Make` returns it with a nil
error. The [result methods](../promise_result.go) read only that snapshot and
return bare `workflow.Halt{}` while pending. On resume, `Execute` assigns the
participant's return values in the original scope. Match the tuple at both ends:

| Callback | Participant returns | `Execute.Output` length |
| --- | --- | --- |
| `promises.Resolve(ctx, id)` | `promise.Result0()` | 0 |
| `promises.Resolve(ctx, id, answer)` | `promise.Result1[string]()` | 1 |
| `promises.Resolve(ctx, id, answer, approved)` | `promise.Result2[string, bool]()` | 2 |
| `promises.Resolve(ctx, id, a, b, c)` | `promise.Result3[A, B, C]()` | 3 |
| `promises.Resolve(ctx, id, a, b, c, d)` | `promise.Result4[A, B, C, D]()` | 4 |
| `promises.Resolve(ctx, id, a, b, c, d, e)` | `promise.Result5[A, B, C, D, E]()` | 5 |

For longer tuples, use `.Scan(&a, &b, &c, &d, &e, &f)` and return the variables and
error from the participant. Wrong arity or a value not assignable to its
Go destination is fatal. `Resolve(ctx, id, nil)` sends **one** nil value,
not zero. The promise store and the workflow [codec](./codec.md) must preserve
output types. The store needs only one `Promise` record per interaction:

| `Promise.State` | Stored value | Payload | `promise.Err()` |
| --- | --- | --- | --- |
| `workflow.PromisePending` | `"pending"` | None | `workflow.Halt{}` |
| `workflow.PromiseResolved` | `"resolved"` | `Result` (zero or more values) | `nil` |
| `workflow.PromiseRejected` | `"rejected"` | `Error` (possibly empty string) | `workflow.ErrPromiseRejected` |

If your store uses Go field names, map the former `Output` to `Result` and
`Failure` to `Error` when reading older records. If it still uses `Settled`,
derive `State` before converting a nullable `Failure` to a string: unsettled
means `pending`, settled with a non-nil `Failure` means `rejected`, and the
remaining rows are `resolved`.

`promise.Error` is the stored rejection message. It can be empty even on a
rejected promise, so use `State` or `promise.Err()` to determine the outcome.
An unknown or missing state is an error, not a pending promise. When reading
`promise.Result` directly, check `promise.Err()` first. Unlike `Result0()`, it
accepts any tuple length:

```go
promise, err := promises.Make(ctx, start)
if err != nil {
    return nil, err
}
if err := promise.Err(); err != nil {
    return nil, err
}
return promise.Result, nil // a participant returning ([]any, error)
```

In this last example the slice is **one** participant output. Use the typed
methods above to return several positional outputs instead.

**Failures:** return a transient dispatch error from `start` for normal retry.
For a terminal failure call `promises.Reject(ctx, id, err)`. Only `err.Error()`
is stored. On resume the result method returns `workflow.ErrPromiseRejected`
with the promise ID and message. It matches `workflow.ErrFatal`, so it won't
be retried automatically. A user declining an approval is a business decision,
not a failure: call `promises.Resolve(ctx, id, false)` so the workflow can branch.

### Dispatch and replay

`Make` derives a stable string `PromiseID` from the process ID and the
[path](./mental-model.md) segment names, including the binding, loop round
and participant. Use one interaction per position. Keep the record for as long
as the call or callback can repeat.

The `start` closure captures participant inputs such as `question`. `Make` stores
neither the closure nor its inputs and does not compare them on replay. Changing
an input at the same position does not create a new promise. If a worker needs
those inputs later, persist them in the application's own job or outbox keyed
by `PromiseID`, not in the promise. Pass `nil` for `start` to create or read a
promise without dispatching anything.

`Make` creates the promise before calling `start`. For direct delivery, use a
promise store that commits independently of the workflow transaction so a
callback can already find the promise. Pass its ID to the recipient for replies
and to the provider for deduplication. If the provider assigns its own ID,
persist the mapping. Return as soon as delivery or enqueueing is durable, not
when the user replies. A detached goroutine can disappear after a worker restart.

The nested `ExecuteWith` dispatch is recorded even when the participant returns
`Halt{}`, so another pending pass does not resend. A failed commit can repeat
`start` with the same ID. This is not exactly-once delivery.

### Settlement and resumption

`Resolve` and `Reject` save the outcome, never workflow variables. An identical
callback leaves the outcome unchanged. A conflicting one returns
`workflow.ErrPromiseAlreadySettled`.

**Manual resumption:** use `workflow.Promises{Repository: repo}`. Without a
`Runtime`, neither method takes a process lock or schedules work. The application
must serialize competing callbacks for each promise and arrange a later
`rt.Execute` or `rt.Schedule` for the stored `ProcessID` after the update commits.

**Automatic resumption:** set `Promises.Runtime`. The helper rereads and saves
under the runtime's process lock, then schedules the stored owner. Call it
outside an open application transaction: the update must commit before scheduling.

- **Retry** `workflow.ErrAlreadyRunningProcess` (an early callback can race
  dispatch) and operational errors. An identical reply schedules again, even
  after an ambiguous failure. [Acknowledge only after success](#3-save-the-reply-then-schedule).
- **Do not retry** `crud.ErrNotFound` for an unknown promise or
  `workflow.ErrPromiseAlreadySettled` for a conflicting outcome.
- If an answer is already available **inside `start`**, calling `Resolve` inline
  with `start`'s own `ctx` reuses the execution lock. `Make` reads the answer
  immediately. Do not pass that context to a later callback.

The [terminal example](../promise_test.go) omits `Promises.Runtime` and calls
`rt.Execute` directly to resume. `ask` writes `Continue? [yes/no]` to stdout and
returns `Halt{}` through `Result1[bool]()`. The terminal reads stdin **after**
`Execute` releases the process lock, then calls `Resolve` with `true` or `false`.
Invalid input prompts again; EOF before an answer calls `Reject` rather than
treating silence as “no”.

### When the application already has its own request model

You can use the same pattern without `Promises`. For instance, register
`ui.Ask` and map two outputs, `"answer"` and `"failure"`, instead of a single
`"reply"`. Here `UserInput` and `Questions` are **application code**:

```go
func (ui UserInput) Ask(ctx context.Context, prompt string) (string, string, error) {
    pid, err := workflow.GetProcessID(ctx)
    if err != nil {
        return "", "", err
    }
    q, err := ui.Questions.OpenOrLoad(ctx, pid, workflow.CurrentPath(ctx), prompt)
    if err != nil {
        return "", "", err
    }
    switch {
    case q.Answer != nil:
        return *q.Answer, "", nil // even an empty string can be an answer
    case q.Failure != "":
        return "", q.Failure, nil // e.g. "expired"; the workflow can branch on it
    default:
        return "", "", workflow.Halt{}
    }
}
```

`OpenOrLoad` returns the existing question or durably opens it for delivery.
It must not send a new prompt on each attempt. A simple implementation uses
the application's existing store:

- **Which process should run?** Store its `ProcessID` on the question.
- **Which question is this?** Give it a string ID for replies. Reuse an
  existing business ID if it identifies this particular interaction. Otherwise
  enforce uniqueness on `(ProcessID, path segment names)` and allocate the ID
  on first insert. Keep segment boundaries, not just a slash-joined string.
  The [path](./mental-model.md) already distinguishes two identical prompts,
  loop rounds and replacement definitions. Reject different input for the same key.
- **Who delivers it?** Persist the request before making it visible to the
  recipient. The row itself can be the work item. Retry dispatch with the same
  ID; a provider that cannot deduplicate may deliver twice. Both copies must
  refer to the same question.

For `myapp`, the application can get channels from `ctx` via
`Runtime.ContextSetup`, prefer a connected terminal to email or chat, and use
configured priorities within each group. Persist the chosen route so a retry
on another worker does not choose again. Return an already available answer
immediately. Otherwise let the UI or messaging system collect it outside the
participant. Never keep the execution context, process lock or a waiting
workflow goroutine alive for the user.

## 2. What survives `Halt`?

The distinction is between **work already written** and **the result of the
call**. For example, to expose the question ID to an operator, the participant
can do this before returning `Halt{}`:

```go
vars, err := workflow.GetVars(ctx)
if err != nil {
    return "", "", err
}
if err := vars.Set(ctx, "last_question_id", q.ID); err != nil {
    return "", "", err
}
return "", "", workflow.Halt{}
```

`vars.ProcessID` is the same ID as `workflow.GetProcessID(ctx)`; there is no
need to look it up twice. The variable is optional. A shared variable name is
not itself a unique key for multiple questions.

| Participant returns | Explicit `Vars.Set` writes | Mapped `Output` and successful call | Next attempt |
| --- | --- | --- | --- |
| Bare `workflow.Halt{}` | Commit | Neither | Caller schedules it |
| Bare `workflow.Suspend{}` | Commit | Neither | Scheduler requeues after `WaitTime` |
| Answer or terminal failure with `nil` error | Commit | Both recorded | Replay reuses the result |
| Ordinary storage error | Roll back this call | Neither | Normal error handling and retry |

The [executor](../idempotent.go) recognises an unwrapped `RuntimeSignal` as
control flow. It commits the workflow event transaction and records no
`EventError` for the signal. A direct `rt.Execute` returns `Halt{}` to its
caller; under `rt.Run` the worker acknowledges the delivery without polling.

Two limits matter:

- `Vars.Set` is **not a commit boundary**. If the application sends the prompt
  and the workflow commit then fails, a fresh UUID generated on retry could
  ask twice. Use the stable key above, or issue the ID in a separate,
  independently committed [top-level step](./participant.md). A sequence
  returned by a participant still shares the enclosing transaction.
- The workflow's rule does not change `comproto.FinishOnePhaseCommit`. That
  helper rolls back on **any** non-nil error. If `OpenOrLoad` starts its own
  transaction, finish it successfully and return pending as data. Only then
  should `Ask` return `Halt{}`. Propagate a failed commit as an error.

## 3. Save the reply, then schedule

The callback uses its own context. Authenticate the sender, validate the reply
and look up the question by its string ID. Never trust a process ID supplied
by the sender. For example, with a callback source that retries until success:

```go
func (ui UserInput) Reply(ctx context.Context, id, answer string) error {
    q, err := ui.Questions.RecordAnswer(ctx, id, answer)
    if err != nil {
        return err
    }
    return ui.Runtime.Schedule(ctx, q.ProcessID)
}
```

`RecordAnswer` commits before returning. Accept the first terminal outcome
atomically, return the same question for an identical duplicate, and reject
unknown IDs or conflicting replies. A permanent delivery failure or a deadline
can use the same path. Progress updates do not need to schedule anything.

**Repeat scheduling, not the decision.** If the callback crashes after saving
the reply or `Schedule` fails, redelivery must still call `Schedule` even when
the answer was already stored. Acknowledge only after success. If the source
cannot guarantee redelivery, persist a `needs_schedule` flag with the result
and have a worker retry it until scheduling succeeds.

There is no need to check whether the process is halted. A reply can race the
first read: the participant either sees it immediately or a queued execution
checks again. The [scheduler](../schedule.go) requeues on process lock
contention. Make sure a fresh read after scheduling sees the committed answer;
a stale pending read could halt again with no future wake-up. Do not consume
the answer on read: the workflow commit itself might need to be retried.

## 4. Test the handoff

Use `wftest.WithProcessID(ctx, pid)` to call an ID-dependent participant
directly. For [tests involving variables](./testing.md), also supply the
runtime's event repository. To prove the transaction behaviour, run through
`workflow.Execute`, not just `ui.Ask`:

1. Execute twice while pending. Expect `Halt{}` both times, one logical
   question and no answer or successful `ask` call. With a `start` function,
   expect a separate successful dispatch call.
2. Save a reply and schedule the stored process ID. Wait for completion and
   check that the answer and successful call were recorded once. See
   [`TestPromises`](../promise_test.go) and [`TestHalt`](../halt_test.go).
   Run `wfcontract.PromiseRepository(repo).Test(t)` against an
   isolated store to check caller-supplied IDs and immediate visibility.
3. In the application, test duplicate and conflicting replies, a crash before
   scheduling, and a reply arriving before `Ask` returns. The same cases apply
   to approvals, job completions and webhooks.

## Related designs

- [Temporal asynchronous completion](https://docs.temporal.io/develop/go/activities/asynchronous-activity)
  separates returning from an activity from completing it. Its
  [idempotency guidance](https://docs.temporal.io/activity-definition#idempotency)
  pairs run and activity identity for retryable effects.
- [AWS Step Functions callback tasks](https://docs.aws.amazon.com/step-functions/latest/dg/connect-to-resource.html)
  use a task token to address one wait, not just a process.
- [Azure Durable Functions](https://learn.microsoft.com/en-us/azure/azure-functions/durable/durable-functions-external-events)
  recommends IDs to deduplicate at-least-once external events.
- [Camunda messages](https://docs.camunda.io/docs/components/concepts/messages/)
  distinguish correlation from message deduplication. Here, the application's
  durable question holds even an early reply.
