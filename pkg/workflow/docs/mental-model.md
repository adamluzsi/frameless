# Mental Model

This document is for people who **change or extend** the `workflow` package:
new built-in definitions, runtime features, adapters, or fixes. The per-feature
docs explain *what* each piece does. This one explains *how the package thinks*,
so that a new solution is expressed in the package's own idioms.

A change can be correct and still be foreign. For example, you could give every
`EventSetVar` a `DeclarationEventID` so that it points at the declaration it
assigns. It would work. But nothing else in the package links events to other
events. Everything else identifies a fact by **where it was recorded** and
**which binding it applies to**, and relies on the **order of the log** to
interpret it. A second identity scheme doubles the ways a fact can be
interpreted, and every fold, replay guard, codec and adapter contract would have
to learn it.

When you face a new problem, the native answer is almost always this:

> Record a fact at a coordinate, and derive everything else by folding the
> ordered log.

---

## The model in one picture

```mermaid
flowchart TD
    D[Definition value: encodable data] --> X[Definition#Execute]
    C[Coordinates in ctx: the Path, with its variable scopes] --> X
    X --> Q{Recorded at this coordinate?}
    Q -- yes --> R[Reuse the recorded result]
    Q -- no --> W[Run participant, condition or ExecuteWith fn]
    W --> A[Append events stamped with coordinates]
    A --> L[(Append-only event log, ordered by EventID)]
    L --> F[Folds: Vars, replay cache, lifecycle, defers]
    F --> X
    R --> X
```

Every execution of a process, whether it is the first run, a retry, a resume
after `Suspend`, or crash recovery, walks the **same definition** with the
**same coordinates**. Whatever is already in the log is reused, and only the
missing tail is appended.

---

## 1. The event log is the only state

- **Append-only.** `EventRepository` (`runtime.go`) is a `Creator`, a
  `FindByProcessID` reader and a transaction protocol. There is no `Update` or
  `Delete`, and there is no "status" row to maintain. Undoing moves forward:
  `Replace` with a compensating definition.
- **Definitions are stateless.** A `Definition` value holds no per-process
  state. `Vars` is not a store: it is a fold over the process's events
  (`foldVars` in `vars.go`).
- **Order is creation order, and `EventID` is its authority.** `EventID` is a
  UUIDv7 (`MakeEventID`), so it sorts in creation order. Timestamps are written
  to agree with it, and `EventRepository#FindByProcessID` returns events by
  timestamp, ascending. The variable fold still re-sorts by `EventID`
  (`sortEvents` in `workflow.go`), because timestamps can tie under a coarse or
  frozen clock. New order-sensitive code should do the same.
- **"Done" is an event, not a flag.** A step is done because a success event
  exists at its `Path`. You never mark it done separately.
- **`EventType()` is for code; the codec's `$type` is for the decoder.**
  `EventType()` is a stable, namespaced constant (`workflow:var:set`), so
  code that walks a process's events can switch on it and depend on it, much
  like a front end that maps an API's constant error code to a localised
  message. The `$type` that `wfjson` stores an event under
  (`workflow:event:var:set`) only tells the decoder which Go type to
  rebuild. They are separate names with separate jobs: neither is derived from
  the other, and they only share the `workflow:` namespace prefix.

**Idiom:** if you need to know something later, record it as an event now, at a
coordinate that you can reconstruct deterministically later.

**Foreign:** caches in a struct, `sync.Map`s keyed by `ProcessID`, a "step
status" table, sorting by `Timestamp`, or editing or deleting events to change
an outcome.

---

## 2. Identity comes from coordinates, not from references

No event references another event's ID. Facts are correlated only by
coordinates:

| Coordinate        | Answers                                   | Comes from                                                     |
| ----------------- | ----------------------------------------- | -------------------------------------------------------------- |
| `ProcessID`       | Which process                             | Caller-owned, `Bind`/`Execute` argument                        |
| `Path`            | **Which step / which execution** of it    | `WithName` and `WithVarScope` segments accumulated in `ctx`    |
| `Path#VarScope()` | **Which variable binding** a fact targets | The `Var` segments of the `Path`, the ones `WithVarScope` adds |
| `Name` / ID       | Which variable / participant / condition  | The definition's own data                                      |

The `Path` is a `pathNode` chain carried in `context.Context` (`path.go`), and
each of its segments is a `Scope`. A segment marked `Var` is a variable scope as
well, the way a block of a Go function is: the variables declared within it are
local to it and to the segments nested in it. So the variable scope of a step is
a prefix of its own path, `Path#VarScope()`, the path up to its last `Var`
segment, and **the identity of a variable scope is its location**:

- One scope is visited by many steps. A `For`'s loop scope (`for`) is where
  `init` runs, and every round is a scope nested in it (`for/[n]`), where `cond`
  and `post` run, so the loop variables `init` declares are visible to all of
  them.
- Two scopes of the same name at different locations are distinct. Sibling
  loops, or the rounds of a loop, never share variables, while a replay of the
  same block is at the very same location, so it sees the same variables again.
- One step can target a scope enclosing its own. An `Increment` inside a loop
  body writes through to the binding in the root scope. Its event is recorded at
  the step's path, with the `Var` segments nested in the target scope unmarked
  (`declarationPath` in `vars.go`): the names still tell which step made it,
  while the `VarScope()` of the event's `Path` is the scope of the binding.

The coordinates are derived, never stored on the definition. A child cannot
know its position, and doesn't need to: the parent puts it in `ctx`.

### Roots

- **Path root:** the `EventUseDefinition.EventID` of the active binding
  (`Runtime.execute`, `WithName(ctx, def.EventID.String())`). A `Replace`
  therefore re-roots every step path, so the new definition starts fresh.
- **Variable scope root:** the empty path, the scope of a path without `Var`
  segments. The path root is not a variable scope, so *derived from code, not
  covered by a dedicated test:* variables in the root scope survive a
  `Replace`, while every scope the built-ins open is nested in the re-rooted
  path, so a new definition never reopens a scope of the one it replaced.

### Segments contributed by the built-ins

| Definition           | Path segments                                         | Of which variable scopes |
| -------------------- | ----------------------------------------------------- | ------------------------ |
| `Sequence`           | `sequence/[i]`                                        | —                        |
| `If`                 | `if/then`, `if/else`                                  | `if`, `then`, `else`     |
| `For`                | `for/init`, `for/[n]/…` (cond, post), `for/[n]/body/…` | `for`, `[n]`, `body`     |
| `ForEach`            | `[i]` or `%v` of the map key                          | the iteration's segment  |
| `Sleep`              | `sleep/<unix-second>` (for the condition)             | —                        |
| `Execute` (and `…With`) | `<ParticipantID or ConditionID>`                   | —                        |
| `SetVar` / `DeclareVar` / `DeleteVar` / `Increment` | `set-var` / `declare-var` / `delete-var` / `inc-op` | — |
| `Defer`              | `defer`, then `<EventDefer.EventID>` when run         | `<EventDefer.EventID>`   |
| `Spawn`              | `spawn/<SpawnName>`                                   | —                        |
| `Join`               | `join[/<SpawnName>]`                                  | —                        |

**Every block is a variable scope.** Like every block in Go, the body of a loop
gets a variable scope of its own on every execution: each `ForEach` iteration,
and the `body` of each `For` round. The loop and the rounds of a `For` get one
too, and so do an `If`, where its condition is evaluated, and the branch it
takes. As a scope is a segment of the path, the scopes are exactly as distinct
as the paths. For example, `Sequence{SetVar, ForEach, For{Do: ForEach}, If}`
walks (`R` is the root, `*` marks a variable scope):

```text
R/sequence/[0]/set-var                  the SetVar, in the root scope
R/sequence/[1]/[0]*                     the first iteration of the ForEach
R/sequence/[2]/for*/init                the init of the For, in the loop's scope
R/sequence/[2]/for*/[0]*                its first round, where cond and post run
R/sequence/[2]/for*/[0]*/body*          the body of its first round
R/sequence/[2]/for*/[0]*/body*/[0]*     the first iteration of the ForEach in that body
R/sequence/[3]/if*                      the If, where its condition is evaluated
R/sequence/[3]/if*/then*                the Then branch, when the condition holds
```

`WithVarScope(ctx, name)` adds a variable scope segment of the given name, the
same way the built-ins do. It is a segment of its own, so it needs no
`WithName` next to it.

**Idiom:** a composite gives every child a segment that is distinct among its
siblings and **deterministic from definition data plus recorded facts**. The
only non-structural segments in the package are recorded `EventID`s (§7) and
`Sleep`'s time bucket (§8), which is deliberately fresh.

**Foreign:** random or time-based segments (other than the deliberate `Sleep`
case), counters kept in memory, or passing a "parent step ID" field down to
children.

---

## 3. Variables are a fold keyed by coordinates

A variable event carries two coordinates:

- `Path`: where it was recorded, meaning which execution made it. Its
  `VarScope()` is which binding it applies to.
- `Name`.

Folding them in `EventID` order produces the bindings.

- **One binding per `(Name, variable scope)`.** A re-declaration in the same
  scope replaces the binding (`varFold` in `vars.go`). Inner scopes shadow outer
  ones, and a deleted binding keeps shadowing.
- **Assignments are bound at write time.** `Set` and `Delete` resolve the name
  from the current scope and record **the scope of the binding they reached**,
  as the `VarScope()` of the event's `Path`: the `Var` segments nested in that
  scope are unmarked on it (`declarationPath`). A later declaration of the same
  name in a nearer scope shadows that binding for future reads. It can never
  retroactively capture earlier assignments. This is how the package answers
  "which declaration does this set belong to?" without a declaration ID.
- **Assigning an undeclared name declares it first.** The declaration goes in
  the current scope, or in the iteration scope for a `ForEach` K/V. The declare
  and the set are two separately idempotent events, and "declared but
  unassigned" is a valid state that a retry resumes from.
- **Replay guard = `(EventType, Path, Name)`.** The built-in variable steps use
  `setOnce`/`declareOnce`/`deleteOnce`, which skip if an event of that type for
  that name already exists at the current path (`varMutationDone`). Because
  every loop round and iteration has its own path, the same `SetVar` inside a
  loop records once per round, not once in total. A set or delete that changed
  nothing records `EventVarNoop` at the step's path. It guards that step on
  replay but never creates, shadows or changes a binding.
- **Record which positions to visit, not copies of their values.** A `ForEach`
  records `EventForEachTraversal` before entering its first body, even when the
  range is empty. Replay revisits these positions in order; a later change to
  the collection cannot skip a suspended body or add new iterations.
- **Derive, don't record, what can be re-derived.** `ForEach` K/V are not
  written to the log as variables. Each iteration records a *reference*
  instead (`EventForEachIteration`: the iteration's `Path`, the collection
  name and the loop's variable names, never a value), and every read
  re-resolves it against the current value of the collection. The position is
  the name of the iteration's last path segment, so a read locates the element
  by it. Because the reference is a fact at a coordinate, every step under the
  iteration's `Path` sees K/V by the plain prefix rule, wherever and whenever
  it runs, a `Defer` hook included; nothing has to carry the iteration along.
  No other execution of a loop body shares an iteration's scope, so `resolve`
  knows that a visible declaration in that scope, or in one nested in it, was
  made within *this* iteration, and lets it shadow K/V whichever was recorded
  first.
- **An iteration is a location, not a state change.** A history recorded
  before iterations were recorded gets its iterations appended once the loop
  is replayed, after the steps within them. So wherever the history is cut at
  a step, like the executor validating a recorded call's `Input` as of that
  call (`historyAt`), the iterations on record are kept in full, while the
  variable changes stop at the cut.

### Worked example

```go
workflow.Sequence{
    workflow.SetVar{Name: "total", Value: 0},                          // sequence/[0]
    workflow.ForEach{Over: "orders", V: "order", Do: workflow.Sequence{ // sequence/[1]
        workflow.SetVar{Name: "status", Value: "seen"},
        workflow.Increment{Name: "total"},
    }},
}
```

With `R` as the binding's `EventID` and two orders, the log records (`*` marks
a variable scope):

| # | Event       | Path                                         | `Path#VarScope()`     | Name     |
| - | ----------- | -------------------------------------------- | --------------------- | -------- |
| 1 | DeclareVar  | `R/sequence/[0]/set-var`                     | *(root)*              | `total`  |
| 2 | SetVar `0`  | `R/sequence/[0]/set-var`                     | *(root)*              | `total`  |
| 3 | DeclareVar  | `R/sequence/[1]/[0]*/sequence/[0]/set-var`   | `R/sequence/[1]/[0]*` | `status` |
| 4 | SetVar      | `R/sequence/[1]/[0]*/sequence/[0]/set-var`   | `R/sequence/[1]/[0]*` | `status` |
| 5 | SetVar `1`  | `R/sequence/[1]/[0]/sequence/[1]/inc-op`     | *(root)*              | `total`  |
| 6 | DeclareVar  | `R/sequence/[1]/[1]*/sequence/[0]/set-var`   | `R/sequence/[1]/[1]*` | `status` |
| 7 | SetVar      | `R/sequence/[1]/[1]*/sequence/[0]/set-var`   | `R/sequence/[1]/[1]*` | `status` |
| 8 | SetVar `2`  | `R/sequence/[1]/[1]/sequence/[1]/inc-op`     | *(root)*              | `total`  |

How to read it:

- Rows 5 and 8 are recorded deep inside an iteration. Their `Path` says so, but
  the iteration's segment is unmarked on it, so its `VarScope()` is the root,
  the scope of the binding they apply to.
- `status` is a different binding per iteration.
- A replay walks the same paths, finds each event at its path, and appends
  nothing.

### Direct `Vars` calls from definition code

`Vars#Set` and `Vars#Delete` are **not** path-guarded. They only skip when the
value is unchanged. That is right inside a participant or an `ExecuteWith`
function: the enclosing recorded call is the guard, because once it succeeds
the function is not called again. In plain definition code, a value that can
differ between attempts, such as a timestamp, a duration or anything read
live, appends a new `EventSetVar` on every replay. Compute such values inside
a recorded step. Use the built-in `SetVar`/`DeclareVar`/`DeleteVar` steps when
you need path-guarded writes from composition code.

---

## 4. A definition is encodable data that names its own coordinates

A `Definition` should be expressible as data that can go over the wire, be
stored, be produced by an end-user builder, and be decoded years later.

- **Name capabilities; don't hold them.** Refer to a participant or condition
  by `ParticipantID`/`ConditionID`. Take dependencies from `ctx` (see
  `ContextSetup`), never from struct fields holding clients, funcs or
  channels.
- **`Execute` starts by claiming its coordinate.** The first line is
  `ctx = WithName(ctx, "<own-name>")`, or `ctx = WithVarScope(ctx, "<own-name>")`
  instead if the definition introduces bindings that must not leak to the
  caller. The scope is a segment of the path, so it is as distinct as the
  location of the step: sibling instances and the rounds of a loop each get
  their own.
  `wfcontract.Definition` asserts that children run below the definition's
  path, that no two child executions share a path, that re-execution
  appends nothing, and that the definition and its events round-trip through
  the codec.
- **Children get distinct, deterministic segments** (§2).
- **Register a namespaced codec tag.** Built-ins use `workflow:<name>` for
  definitions and `workflow:event:<name>` for events (`wfjson.NewCodec`).
  Custom code uses its own namespace (`acme:…`). The tag is chosen at
  registration; it is not read from `Error()` or `EventType()` and doesn't
  have to equal them.
- **Validate from data.** Invalid data returns `ErrFatal`/`ErrInvalidDefinition`
  (not retried), via `validate.Validatable` when it can be checked up front.
- **Control flow is re-derived, not remembered.** For example, `Break` is a
  `Definition` evaluated against variables, not a runtime signal with its own
  record.

**Foreign:** closures in definitions, definition fields that change during
execution, runtime special-cases for one definition type (the runtime only
knows `Definition#Execute` and ctx), or a definition that reads its own
position from a field instead of from `ctx`.

---

## 5. One recording primitive: the idempotent executor

Everything that must happen once per coordinate goes through
`idempotentExecutor` (`idempotent.go`). Its public faces are:

- `Execute` with a `Participant` or `Condition`,
- `Execute#ExecuteWith` (your own step logic under a `ParticipantID`),
- `Execute#EvaluateWith` (your own condition under a `ConditionID`).

For example, `wftemplate.Condition` has no recording logic of its own. It is
just `EvaluateWith` under the fixed ID `template-condition`.

Its rules:

- **A cache hit** needs the same ID at the same `Path`, the same input values
  (as the history saw them on entry to the call), and matching input/output
  arity. A new call allocates its event ID at this point, before the participant
  can write to its own inputs; the success event is only appended on return.
- **Only success is recorded.** A genuine failure rolls back the call's events.
  Its `EventError` audit is constructed at the failure point (`recordErrorEvent`)
  and written best-effort after the outermost executor transaction has finished,
  using that executor's original context. Nested audits therefore survive the
  enclosing rollback, and stores that lock on reads do not deadlock on an audit
  write. Audits are flushed synchronously before the executor returns, but are
  not crash-durable until written. A signal leaves no call record or failure audit.
- **Transactions nest.** The events of a call and of the calls made inside it
  commit together (`commitEventsTx`). Signals commit what was recorded before
  them. An unwrapped `Break` keeps the work it exits in an enclosing loop;
  outside a loop it is an error. Ordinary failures and panics roll back.

**Idiom:** a new feature that needs "do this once and remember the answer"
reuses `ExecuteWith`/`EvaluateWith` under a stable, namespaced ID.

**Foreign:** a new event type plus a hand-written "have I done this?" lookup
for something the executor already models.

---

## 6. Participants: one idempotent effect, or a definition of them

A participant should do exactly one of two things:

1. **Perform one idempotent effect** and return `nil` (plus outputs). The
   success event is its "done" marker.
2. **Return a `Definition`** of steps, each of which is idempotent on its own.
   The returned definition is recorded with the call and, on every later pass,
   walked again under the call's path. Finished steps replay, and the first
   unfinished one continues. The tree grows by appending, never by editing.

Why not do A, B and C inside one participant? If it fails after B, nothing is
recorded, so the whole participant runs again from A. There is no coordinate
for "A and B are done", so recovery must be hand-built inside the participant.
Returning `Sequence{Execute A, Execute B, Execute C}` gives each piece its own
coordinate and record.

Caveats that belong to the model:

- A returned definition runs **inside the producer's transaction**. An ordinary
  failure deep inside can roll back the producer's record and its earlier
  nested successes. If you need independent commit boundaries, use top-level
  `Sequence` steps.
- **Orchestrate, don't bundle.** Mint shared values such as idempotency keys and
  IDs in their own recorded step, before the steps that use them
  (`participant.md`).
- Recording a result is not exactly-once for external effects. Use business
  idempotency keys.

---

## 7. A recorded event's ID roots the definition it carries

When an event carries a definition to run later, that event's `EventID` becomes
the coordinate segment for it:

- `EventUseDefinition.EventID` is the root `Path` segment of the binding.
- `EventDefer.EventID` is appended to the `Path` of the registration, as a
  variable scope, when the deferred definition runs (`EventDefer#Context` in
  `defer.go`). Registration is deduplicated by the `Path` where `Defer` ran.
- A participant's returned definition is walked under the recorded call's path.

This is the one sanctioned way to get a unique yet replay-stable segment: it is
unique because it is an ID, and stable because it has been recorded.

**Foreign:** generating a fresh UUID for a segment at execution time. It would
differ on every replay.

---

## 8. To get a different answer, move to a different coordinate

A recorded answer is final at its coordinate. When the semantics call for
asking again, the package varies the **path**. It never deletes or edits the
old answer.

- `Sleep` evaluates its condition under `sleep/<unix-second>`, so each attempt
  asks anew. The wake-up is recorded as `EventSleepCompleted` at the `Sleep`'s
  own path, so a woken `Sleep` stays woken on replay.
- `Replace` changes the definition by appending a new `EventUseDefinition`,
  which re-roots every path (§2).
- Loop rounds and iterations get new paths, so the same body records anew per
  round (§3).

---

## 9. Signals are control flow, not errors

`RuntimeSignal`s (`Suspend`, `Halt`, `Replace`, `Complete`, `Terminate`) travel
through the `error` channel, but they are not failures.

- They are detected by a plain **type assertion** (`isRuntimeSignal`), so
  **never wrap them**.
- They are not retried and do not roll back what was recorded before them.
- `Suspend`/`Halt` leave no call record, so the signaling step is asked again
  on the next attempt. Explicit `Vars.Set` writes commit, but mapped outputs
  are not written. Keep pre-signal work cheap and repeatable; see
  [Waiting for user input](./external-event.md).
- `Replace` is recorded as a new binding (§8).

Non-signal errors are classified by what the runtime should do:

- `ErrFatal`/`ErrInvalidDefinition`: no retry, the message is dropped.
- A missing participant or a signature mismatch is an **availability**
  problem. Work is preserved and the process is requeued while a compatible
  deployment rolls out.
- Everything else goes to `RetryStrategy`.

**Idiom:** new "stop, pause or redirect" behavior is a signal or a definition,
not an error string to match on. If the behavior can be re-derived from state,
prefer a definition (as with `Break`).

---

## 10. Budgets are cooperative and stop only at progress boundaries

The execution TTL never interrupts a step halfway.

- The runtime suspends only **after** fresh progress has been recorded.
- Cached replays never trigger a suspend.
- Nested fresh activities finish before the budget yields (`ctxTTL.Active` in
  `context.go`).

This keeps "what was committed" aligned with "what the log says is done."

---

## 11. The caller owns identity, and the log owns lifecycle

- **The caller mints the `ProcessID`** and can therefore make `Bind`
  idempotent. `Bind` on an already bound process is a no-op.
- **Lifecycle outcomes are events** (`EventCompleted`, `EventTerminated`), not
  fields. `IsFinished` asks for either outcome in one read. If the log has both,
  no outcome query reports success.
- **Deferred definitions run LIFO** before the outcome is recorded.
- **Child processes are identified by the `Path` of their `Spawn`** within the
  parent, so a `Spawn` in a loop body spawns a child per round. A `Join`
  addresses them by `SpawnName`, and joins the one closest to it, like a Go
  name refers to the closest declaration.

---

## 12. Ports are role interfaces with executable contracts

The runtime talks to small role interfaces (`EventRepository`, `Queue`,
`NotificationBroadcast`, `ProcessLocks`, `Codec`, the registries). Each one has
a contract suite in `wfcontract` that states its behavior as tests.

- To add a capability to a port, extend its contract first. Every adapter must
  then prove the new behavior.
- To depend on a new external behavior, add a role interface and a contract.
  Don't type-assert to a concrete adapter.

---

## 13. Evolve by appending

Recorded histories outlive the code that wrote them.

- **Paths are positional.** Inserting or reordering steps in a bound
  definition, or in a code-built child tree, shifts every later path and breaks
  replay of existing processes. Append instead, or ship the change as a new
  binding through `Replace` or a migration.
- **Changing a built-in's segments is a breaking change** for every stored
  history, however cosmetic it looks.
- **Wire tags are forever.** Keep a retired tag decodable: link it to the new
  tag as an alias with `jsonkit.CodecRegisterTypeID` when only the tag changes,
  or register it with `jsonkit.CodecRegisterMigration`, which reads its data
  into the type that replaced it, when the shape changes too.
- **The `internal/promise` fixtures are never edited.** If a
  change needs them edited, the change breaks the promise.

---

## Checklist: adding a built-in or custom `Definition`

1. It is a plain value type. Every field is data, and it has an `Error()`
   name.
2. `Execute` begins with `WithName`, or with `WithVarScope` instead if it
   introduces local bindings.
3. Each child gets a distinct, deterministic segment.
4. Anything non-deterministic (time, randomness, I/O) happens inside
   `ExecuteWith`/`EvaluateWith` or a participant.
5. Variable writes from composition code go through the path-guarded steps
   (§3).
6. Signals are returned unwrapped, and invalid data is `ErrFatal`.
7. It is registered in the codec under a namespaced tag, with a DTO if the
   shape may diverge.
8. `wfcontract.Definition` passes: re-execution appends nothing, children
   run below the definition's path, each execution at a distinct one, and the
   definition and its events round-trip through the runtime's codec.

## Foreign solution → native solution

| Tempting solution                                          | Native idiom                                                                 |
| ---------------------------------------------------------- | ---------------------------------------------------------------------------- |
| `DeclarationEventID` on `EventSetVar`                      | Record the scope of the binding the name resolved to, as the `Path#VarScope()` of the event; fold in `EventID` order |
| "Step status" field or table                               | A success event at the step's `Path` is the status                           |
| In-memory cache or `sync.Map` per process                  | An event plus a fold, or `ExecuteWith`                                       |
| Update or delete an event to change an answer              | Ask at a new coordinate (`Sleep`) or `Replace` with compensation             |
| Sort or decide by `Timestamp`                              | Sort by `EventID` (UUIDv7)                                                   |
| Parent-ID field passed to children                         | The parent adds a `WithName` segment to `ctx`                                |
| Fresh UUID as a path segment                               | A *recorded* event's `EventID` as the segment (§7)                           |
| Participant doing A, B, C internally                       | Return `Sequence{Execute A, Execute B, Execute C}`, or split at top level    |
| New "run once" mechanism for custom logic                  | `Execute#ExecuteWith` / `Execute#EvaluateWith` under a stable ID             |
| `fmt.Errorf("…: %w", workflow.Suspend{})`                  | Return the signal as is                                                      |
| Client, func or channel field on a definition              | Capability ID plus dependencies from `ctx`                                   |
| Insert a step into a bound definition                      | Append, `Replace`, or migrate                                                |
| Record the ForEach element per iteration                   | Record the iteration as a reference at its `Path` (`EventForEachIteration`), and re-resolve the element on read |
| Carry state for a later step in `ctx`, then persist it for hooks | Record it as a fact at a coordinate, so every step under that `Path` sees it |
| Branch on the stored `$type` to react to a kind of event   | Switch on the event's Go type or its `EventType()` constant                 |

---

## Known deviations: don't copy these

These are places where the current code or docs don't fully follow the model.
Treat them as open questions. Don't use them as precedent, and don't "fix" them
without a migration story (§13).

- **`ForEach` contributes no `foreach` path segment.** Every other composite
  names itself. `ForEach` adds only `[i]` or the key.
- **The `Timed` example in `custom-definition.md`** calls `Vars#Set` with
  `time.Since(...)` from plain definition code. Per §3, each replay appends a
  new `elapsed` event. This was observed across one `Suspend`/resume: two
  `elapsed` events. The skill's copy records the clock reads inside
  `ExecuteWith` instead.
- **Not everything orders by `EventID`.** `Runtime.execute` picks the active
  binding by `Timestamp`, and `Defer` unwinds in repository (timestamp) order.
  Both rely on timestamps agreeing with creation order.

---

## Where to go next

- [Glossary](./glossary.md): vocabulary
- [Definitions](./definition.md) and [Custom Definitions](./custom-definition.md): authoring
- [Variables](./vars.md): scope rules in detail
- [Participants](./participant.md): return values, transactions, follow-ups
- [Signals](./signal.md): per-signal persistence and retry
- [Codec](./codec.md): wire format and migrations
- [Testing](./testing.md): `wftest` and `wfcontract`
