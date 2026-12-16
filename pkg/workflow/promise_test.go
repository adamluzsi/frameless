package workflow_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"go.llib.dev/frameless/adapter/memory"
	"go.llib.dev/frameless/pkg/enum"
	"go.llib.dev/frameless/pkg/iterkit"
	"go.llib.dev/frameless/pkg/synckit"
	"go.llib.dev/frameless/pkg/workflow"
	"go.llib.dev/frameless/pkg/workflow/wfcontract"
	"go.llib.dev/frameless/pkg/workflow/wftest"
	"go.llib.dev/frameless/port/crud"
	"go.llib.dev/testcase"
	"go.llib.dev/testcase/assert"
	"go.llib.dev/testcase/let"
)

// The terminal owns the blocking read, not the workflow participant.
func ExamplePromises_userInput() {
	if err := runPromisePrompt(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

func runPromisePrompt(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	rt := workflow.Runtime{
		Events: &memory.WorkflowEventRepository{},
		Locks:  &memory.WorkflowProcessLocks{},
	}
	// The terminal is the only writer and resumes the process itself.
	promises := workflow.Promises{
		Repository: memory.NewRepository[workflow.Promise, workflow.PromiseID](memory.NewMemory()),
	}

	var promiseID workflow.PromiseID
	asyncUserInput := func(ctx context.Context, question string) (bool, error) {
		promise, err := promises.Make(ctx, func(_ context.Context, id workflow.PromiseID) error {
			promiseID = id
			_, err := fmt.Fprintln(stdout, question, "[yes/no]")
			return err
		})
		if err != nil {
			return false, err
		}
		return promise.Result1[bool]()
	}
	rt.Participants = workflow.Participants{"ask": asyncUserInput}
	pid, err := workflow.MakeProcessID()
	if err != nil {
		return err
	}
	if err := rt.Bind(ctx, pid, workflow.Sequence{
		workflow.SetVar{Name: "question", Value: "Continue?"},
		workflow.Execute{
			Participant: "ask",
			Input:       []workflow.VarName{"question"},
			Output:      []workflow.VarName{"answer"},
		},
	}); err != nil {
		return err
	}
	if err := rt.Execute(ctx, pid); !errors.Is(err, workflow.Halt{}) {
		return err
	}

	// Execute has released the process lock. Even a piped reply can now settle the promise safely.
	yes, err := readYesNo(stdin, stdout)
	if err != nil {
		err = promises.Reject(ctx, promiseID, err)
	} else {
		err = promises.Resolve(ctx, promiseID, yes)
	}
	if err != nil {
		return err
	}
	if err := rt.Execute(ctx, pid); err != nil {
		return err
	}
	answer, err := (workflow.Vars{ProcessID: pid, EventsRepository: rt.Events}).Get(ctx, "answer")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "Answer:", answer)
	return err
}

func readYesNo(stdin io.Reader, stdout io.Writer) (bool, error) {
	scanner := bufio.NewScanner(stdin)
	for scanner.Scan() {
		text := strings.ToLower(strings.TrimSpace(scanner.Text()))
		switch text {
		case "yes", "y":
			return true, nil
		case "no", "n":
			return false, nil
		}
		if answer, err := strconv.ParseBool(text); err == nil {
			return answer, nil
		}
		if _, err := fmt.Fprintln(stdout, "Please enter yes or no."); err != nil {
			return false, err
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	return false, io.EOF
}

func TestPromises_terminalPrompt(t *testing.T) {
	s := testcase.NewSpec(t)
	stdin := let.VarOf(s, "yes\n")
	stdout := let.Var(s, func(t *testcase.T) *strings.Builder { return new(strings.Builder) })
	act := func(t *testcase.T) error {
		return runPromisePrompt(t.Context(), strings.NewReader(stdin.Get(t)), stdout.Get(t))
	}

	for input, expected := range map[string]bool{
		"yes\n": true, " Y \r\n": true, "no\n": false, "N": false,
		"TRUE\n": true, "false\n": false, "1": true, "0": false,
	} {
		s.Test(fmt.Sprintf("%q resumes the process with %t", input, expected), func(t *testcase.T) {
			stdin.Set(t, input)
			assert.NoError(t, act(t))
			assert.Equal(t, stdout.Get(t).String(), fmt.Sprintf("Continue? [yes/no]\nAnswer: %t\n", expected))
		})
	}
	s.When("the first answer is invalid", func(s *testcase.Spec) {
		stdin.LetValue(s, "maybe\n No \n")
		s.Then("the terminal asks again without dispatching another question", func(t *testcase.T) {
			assert.NoError(t, act(t))
			assert.Equal(t, stdout.Get(t).String(), "Continue? [yes/no]\nPlease enter yes or no.\nAnswer: false\n")
		})
	})
	s.When("stdin closes without an answer", func(s *testcase.Spec) {
		stdin.LetValue(s, "")
		s.Then("the process receives a terminal failure rather than a negative answer", func(t *testcase.T) {
			var failure workflow.ErrPromiseRejected
			assert.True(t, errors.As(act(t), &failure))
			assert.Equal(t, failure.Message, io.EOF.Error())
			assert.Equal(t, stdout.Get(t).String(), "Continue? [yes/no]\n")
		})
	})
}

func TestPromises(t *testing.T) {
	s := testcase.NewSpec(t)

	type reply struct{ Answer, Failure string }
	env := bindEnv(s)
	runtime := let.Var(s, func(t *testcase.T) *workflow.Runtime {
		rt := env.runtime.Get(t)
		return &rt
	})
	repository := let.Var(s, func(t *testcase.T) *memory.Repository[workflow.Promise, workflow.PromiseID] {
		return memory.NewRepository[workflow.Promise, workflow.PromiseID](memory.NewMemory())
	})
	dispatches := let.Var(s, func(t *testcase.T) *synckit.Slice[workflow.PromiseID] {
		return new(synckit.Slice[workflow.PromiseID])
	})
	subject := let.Var(s, func(t *testcase.T) workflow.Promises {
		return workflow.Promises{Repository: repository.Get(t), Runtime: runtime.Get(t)}
	})
	withoutRuntime := func(t *testcase.T) workflow.Promises {
		return workflow.Promises{Repository: repository.Get(t)}
	}
	queue := let.Var(s, func(t *testcase.T) *availabilityQueue {
		rt := runtime.Get(t)
		recorder := &availabilityQueue{Queue: rt.Queue}
		rt.Queue = recorder
		return recorder
	})
	prompt := let.Var(s, func(t *testcase.T) string { return t.Random.String() })
	type dispatch = func(context.Context, workflow.PromiseID, string) error
	send := let.Var(s, func(t *testcase.T) dispatch {
		repo, sent, caller := repository.Get(t), dispatches.Get(t), t.Context()
		question := prompt.Get(t)
		return func(ctx context.Context, id workflow.PromiseID, input string) error {
			// A callback on another connection must be able to find the promise already.
			promise, found, err := repo.FindByID(caller, id)
			if err != nil {
				return err
			}
			if !found || promise.State != workflow.PromisePending {
				return errors.New("dispatch before pending promise became visible")
			}
			if input != question {
				return errors.New("dispatch did not receive the participant's question")
			}
			sent.Append(id)
			return nil
		}
	})
	ask := workflow.Execute{Participant: "ask", Input: []workflow.VarName{"question"}, Output: []workflow.VarName{"reply"}}
	definition := let.Var(s, func(t *testcase.T) workflow.Definition {
		return workflow.Sequence{workflow.SetVar{Name: "question", Value: prompt.Get(t)}, ask}
	})
	process := let.Var(s, func(t *testcase.T) workflow.ProcessID {
		rt, pid := runtime.Get(t), wftest.MakeProcessID(t)
		promises, dispatch := subject.Get(t), send.Get(t)
		rt.Participants = workflow.Participants{"ask": func(ctx context.Context, question string) (reply, error) {
			promise, err := promises.Make(ctx, func(ctx context.Context, id workflow.PromiseID) error {
				return dispatch(ctx, id, question)
			})
			if err != nil {
				return reply{}, err
			}
			return promise.Result1[reply]()
		}}
		assert.NoError(t, rt.Bind(t.Context(), pid, definition.Get(t)))
		return pid
	})
	allPromises := func(t *testcase.T) []workflow.Promise {
		t.Helper()
		rows, err := iterkit.CollectE(repository.Get(t).FindAll(t.Context()))
		assert.NoError(t, err)
		return rows
	}
	onlyPromise := func(t *testcase.T) workflow.Promise {
		t.Helper()
		rows := allPromises(t)
		assert.Equal(t, len(rows), 1)
		return rows[0]
	}

	s.Describe("#Make", func(s *testcase.Spec) {
		act := func(t *testcase.T) error {
			return runtime.Get(t).Execute(t.Context(), process.Get(t))
		}

		s.Test("pending executions commit one dispatch but no answer or successful ask", func(t *testcase.T) {
			rt, pid := runtime.Get(t), process.Get(t)
			for range 2 {
				assert.Equal[error](t, act(t), workflow.Halt{})
				promise := onlyPromise(t)
				assert.Equal(t, promise, workflow.Promise{ID: promise.ID, ProcessID: pid, State: workflow.PromisePending})
				assert.Equal(t, dispatches.Get(t).ToSlice(), []workflow.PromiseID{promise.ID})
				_, found, err := getVars(t, *rt, pid).Lookup(t.Context(), "reply")
				assert.NoError(t, err)
				assert.False(t, found)
				for _, event := range mustHistory(t, *rt, pid) {
					switch e := event.(type) {
					case workflow.EventParticipant:
						assert.NotEqual(t, e.ParticipantID, ask.Participant)
					case workflow.EventError, workflow.EventCompleted:
						t.Fatalf("unexpected event while pending: %#v", e)
					}
				}
			}
		})

		s.Test("a fresh worker consumes even a zero reply and records the mapped result", func(t *testcase.T) {
			assert.ErrorIs(t, act(t), workflow.Halt{})
			promise := onlyPromise(t)
			rt := env.runtime.Get(t)
			resumed := workflow.Promises{Repository: repository.Get(t), Runtime: &rt}
			rt.Participants = workflow.Participants{"ask": func(ctx context.Context, question string) (reply, error) {
				promise, err := resumed.Make(ctx, nil)
				if err != nil {
					return reply{}, err
				}
				return promise.Result1[reply]()
			}}
			before := mustHistory(t, rt, promise.ProcessID)
			assert.NoError(t, resumed.Resolve(t.Context(), promise.ID, reply{}))
			assert.Equal(t, mustHistory(t, rt, promise.ProcessID), before, "the callback must not write variables")
			t.Go(rt.Run)
			env.mustProcessCompletionIs(t, promise.ProcessID, true)
			assert.Equal[any](t, getVar(t, rt, promise.ProcessID, "reply"), reply{})
			assert.OneOf(t, mustHistory(t, rt, promise.ProcessID), func(t testing.TB, event workflow.Event) {
				call, ok := event.(workflow.EventParticipant)
				assert.True(t, ok)
				assert.Equal(t, call.ParticipantID, ask.Participant)
				assert.Equal(t, call.Output, []any{reply{}})
			})
		})

		s.Test("a lost dispatch commit repeats delivery with the original promise ID", func(t *testcase.T) {
			rt, armed, failure := runtime.Get(t), true, t.Random.Error()
			rt.Events = failingCommitEventRepository{WorkflowEventRepository: env.events.Get(t), Armed: &armed, Err: failure}
			assert.ErrorIs(t, act(t), failure)
			promise := onlyPromise(t)
			assert.Equal(t, dispatches.Get(t).ToSlice(), []workflow.PromiseID{promise.ID})

			armed = false
			assert.ErrorIs(t, act(t), workflow.Halt{})
			assert.Equal(t, onlyPromise(t), promise)
			assert.Equal(t, dispatches.Get(t).ToSlice(), []workflow.PromiseID{promise.ID, promise.ID})
		})

		s.Test("a lost output commit leaves the answer available without another dispatch", func(t *testcase.T) {
			assert.ErrorIs(t, act(t), workflow.Halt{})
			promise, answer := onlyPromise(t), reply{Answer: "yes"}
			assert.NoError(t, subject.Get(t).Resolve(t.Context(), promise.ID, answer))
			rt, armed, failure := runtime.Get(t), true, t.Random.Error()
			rt.Events = failingCommitEventRepository{WorkflowEventRepository: env.events.Get(t), Armed: &armed, Err: failure}
			assert.ErrorIs(t, act(t), failure)
			_, found, err := getVars(t, *rt, promise.ProcessID).Lookup(t.Context(), "reply")
			assert.NoError(t, err)
			assert.False(t, found)

			armed = false
			assert.NoError(t, act(t))
			assert.Equal[any](t, getVar(t, *rt, promise.ProcessID, "reply"), answer)
			assert.Equal(t, dispatches.Get(t).ToSlice(), []workflow.PromiseID{promise.ID})
		})

		s.When("the stored promise belongs to another process", func(s *testcase.Spec) {
			s.Before(func(t *testcase.T) {
				assert.Must(t).ErrorIs(act(t), workflow.Halt{})
				promise := onlyPromise(t)
				promise.ProcessID = wftest.MakeProcessID(t)
				assert.Must(t).NoError(repository.Get(t).Update(t.Context(), &promise))
			})
			s.Then("it refuses to reuse the promise", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), workflow.ErrFatal)
			})
		})

		s.When("dispatch failed after the provider may have received the question", func(s *testcase.Spec) {
			failure := let.Error(s)
			send.Let(s, func(t *testcase.T) dispatch {
				dispatch, first := send.Super(t), true
				return func(ctx context.Context, id workflow.PromiseID, input string) error {
					if err := dispatch(ctx, id, input); err != nil {
						return err
					}
					if first {
						first = false
						return failure.Get(t)
					}
					return nil
				}
			})
			s.Then("only the failed dispatch repeats and uses the same promise ID", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), failure.Get(t))
				pending := onlyPromise(t)
				assert.Equal(t, pending.State, workflow.PromisePending)
				assert.Equal[error](t, pending.Err(), workflow.Halt{})
				id := pending.ID
				assert.ErrorIs(t, act(t), workflow.Halt{})
				assert.ErrorIs(t, act(t), workflow.Halt{})
				assert.Equal(t, dispatches.Get(t).ToSlice(), []workflow.PromiseID{id, id})
			})
		})

		s.When("the provider already knows the terminal outcome", func(s *testcase.Spec) {
			send.Let(s, func(t *testcase.T) dispatch {
				promises := subject.Get(t)
				return func(ctx context.Context, id workflow.PromiseID, _ string) error {
					return promises.Resolve(ctx, id, reply{Failure: "expired"})
				}
			})
			s.Then("a synchronous Resolve returns a business outcome as data without halting", func(t *testcase.T) {
				assert.NoError(t, act(t))
				assert.Equal[any](t, getVar(t, *runtime.Get(t), process.Get(t), "reply"), reply{Failure: "expired"})
			})
		})

		s.When("the same question is asked at two positions in each round", func(s *testcase.Spec) {
			definition.Let(s, func(t *testcase.T) workflow.Definition {
				return workflow.Sequence{
					workflow.SetVar{Name: "questions", Value: []string{prompt.Get(t), prompt.Get(t)}},
					workflow.ForEach{Over: "questions", V: "question", Do: workflow.Sequence{ask, ask}},
				}
			})
			s.Then("each call has a distinct ID and replay writes each answer once in its iteration", func(t *testcase.T) {
				answers := []reply{{Answer: "a"}, {Answer: "b"}, {Answer: "c"}, {Answer: "d"}}
				for i, answer := range answers {
					assert.ErrorIs(t, act(t), workflow.Halt{})
					ids := dispatches.Get(t).ToSlice()
					assert.Equal(t, len(ids), i+1)
					assert.Unique(t, ids)
					assert.NoError(t, subject.Get(t).Resolve(t.Context(), ids[i], answer))
				}
				assert.NoError(t, act(t))
				var got []reply
				var scopes []workflow.Path
				for _, event := range mustHistory(t, *runtime.Get(t), process.Get(t)) {
					if set, ok := event.(workflow.EventSetVar); ok && set.Name == "reply" {
						got = append(got, set.Value.(reply))
						scopes = append(scopes, set.Path.VarScope())
					}
				}
				assert.Equal(t, got, answers)
				assert.NotEmpty(t, scopes[0])
				assert.Equal(t, scopes[0], scopes[1])
				assert.NotEqual(t, scopes[1], scopes[2])
				assert.Equal(t, scopes[2], scopes[3])
			})
		})
	})

	s.Test("one helper supports different participant signatures and positional outputs", func(t *testcase.T) {
		promises, rt, pid := subject.Get(t), runtime.Get(t), wftest.MakeProcessID(t)
		var ids []workflow.PromiseID
		var sent []any
		start := func(ctx context.Context, id workflow.PromiseID) error {
			ids = append(ids, id)
			return nil
		}
		rt.Participants = workflow.Participants{
			"notify": func(ctx context.Context) error {
				promise, err := promises.Make(ctx, start)
				if err != nil {
					return err
				}
				return promise.Result0()
			},
			"decide": func(ctx context.Context, question string, attempt int) (string, bool, error) {
				promise, err := promises.Make(ctx, func(ctx context.Context, id workflow.PromiseID) error {
					sent = []any{question, attempt}
					return start(ctx, id)
				})
				if err != nil {
					return "", false, err
				}
				return promise.Result2[string, bool]()
			},
		}
		ctx := t.Context()
		assert.NoError(t, rt.Bind(ctx, pid, workflow.Sequence{
			workflow.Execute{Participant: "notify"},
			workflow.SetVar{Name: "question", Value: "Continue?"},
			workflow.SetVar{Name: "attempt", Value: 1},
			workflow.Execute{Participant: "decide", Input: []workflow.VarName{"question", "attempt"}, Output: []workflow.VarName{"answer", "approved"}},
		}))
		assert.Equal[error](t, rt.Execute(ctx, pid), workflow.Halt{})
		assert.Equal(t, len(ids), 1)
		assert.NoError(t, promises.Resolve(ctx, ids[0]))
		assert.Equal(t, onlyPromise(t), workflow.Promise{ID: ids[0], ProcessID: pid, State: workflow.PromiseResolved})
		assert.NoError(t, promises.Resolve(ctx, ids[0], []any{}...))
		assert.ErrorIs(t, promises.Resolve(ctx, ids[0], nil), workflow.ErrPromiseAlreadySettled)
		assert.Equal[error](t, rt.Execute(ctx, pid), workflow.Halt{})
		assert.Equal(t, len(ids), 2)
		assert.Equal(t, sent, []any{"Continue?", 1})
		assert.NoError(t, promises.Resolve(ctx, ids[1], "yes", true))
		assert.NoError(t, rt.Execute(ctx, pid))
		assert.Equal[any](t, getVar(t, *rt, pid, "answer"), "yes")
		assert.Equal[any](t, getVar(t, *rt, pid, "approved"), true)
		assert.Equal(t, len(ids), 2)
	})

	s.Describe("#Reject", func(s *testcase.Spec) {
		id := let.Var(s, func(t *testcase.T) workflow.PromiseID {
			assert.ErrorIs(t, runtime.Get(t).Execute(t.Context(), process.Get(t)), workflow.Halt{})
			return onlyPromise(t).ID
		})
		cause := let.Error(s)
		act := func(t *testcase.T) error {
			return subject.Get(t).Reject(t.Context(), id.Get(t), cause.Get(t))
		}

		queue.EagerLoading(s)
		s.Test("a terminal failure reschedules the owner but is not retried on resume", func(t *testcase.T) {
			rt := runtime.Get(t)
			assert.NoError(t, act(t))
			assert.NoError(t, subject.Get(t).Reject(t.Context(), id.Get(t), errors.New(cause.Get(t).Error())))
			assert.Equal(t, len(queue.Get(t).Requests()), 2)
			assert.Equal(t, queue.Get(t).Requests()[0].ProcessID, process.Get(t))
			assert.ErrorIs(t, subject.Get(t).Resolve(t.Context(), id.Get(t)), workflow.ErrPromiseAlreadySettled)
			assert.ErrorIs(t, subject.Get(t).Reject(t.Context(), id.Get(t), errors.New("other failure")), workflow.ErrPromiseAlreadySettled)

			rt.RetryStrategy = scheduleRetryAttempts(3)
			err := rt.Execute(t.Context(), process.Get(t))
			assert.ErrorIs(t, err, workflow.ErrFatal)
			var failure workflow.ErrPromiseRejected
			assert.True(t, errors.As(err, &failure))
			assert.Equal(t, failure.ID, id.Get(t))
			assert.Equal(t, failure.Message, cause.Get(t).Error())
			var audits []workflow.EventError
			for _, event := range mustHistory(t, *rt, process.Get(t)) {
				if audit, ok := event.(workflow.EventError); ok {
					audits = append(audits, audit)
				}
			}
			assert.Equal(t, len(audits), 1)
			assert.Equal(t, dispatches.Get(t).ToSlice(), []workflow.PromiseID{id.Get(t)})
		})
		s.When("Runtime is omitted", func(s *testcase.Spec) {
			subject.Let(s, withoutRuntime)
			s.Then("the failure is saved for manual resumption without scheduling the process", func(t *testcase.T) {
				assert.NoError(t, act(t))
				assert.NoError(t, act(t))
				message := cause.Get(t).Error()
				assert.Equal(t, onlyPromise(t), workflow.Promise{ID: id.Get(t), ProcessID: process.Get(t), State: workflow.PromiseRejected, Error: message})
				assert.Empty(t, queue.Get(t).Requests())

				err := runtime.Get(t).Execute(t.Context(), process.Get(t))
				assert.ErrorIs(t, err, workflow.ErrPromiseRejected{ID: id.Get(t), Message: message})
			})
		})
		s.When("the cause has an empty message", func(s *testcase.Spec) {
			cause.Let(s, func(t *testcase.T) error { return errors.New("") })
			s.Then("it remains a rejection rather than a successful empty tuple", func(t *testcase.T) {
				assert.NoError(t, act(t))
				err := runtime.Get(t).Execute(t.Context(), process.Get(t))
				assert.ErrorIs(t, err, workflow.ErrPromiseRejected{ID: id.Get(t)})
			})
		})
		s.When("the promise was resolved without outputs", func(s *testcase.Spec) {
			cause.Let(s, func(t *testcase.T) error { return errors.New("") })
			s.Before(func(t *testcase.T) {
				assert.Must(t).NoError(subject.Get(t).Resolve(t.Context(), id.Get(t)))
			})
			s.Then("an empty rejection cannot replace the success or schedule another execution", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), workflow.ErrPromiseAlreadySettled)
				assert.Equal(t, onlyPromise(t).State, workflow.PromiseResolved)
				assert.NoError(t, onlyPromise(t).Result0())
				assert.Equal(t, len(queue.Get(t).Requests()), 1)
			})
		})
		s.When("the cause is nil", func(s *testcase.Spec) {
			cause.LetValue(s, nil)
			s.Then("it does not turn the promise into a successful empty tuple", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), workflow.ErrFatal)
				assert.Equal(t, onlyPromise(t).State, workflow.PromisePending)
			})
		})
	})

	s.Describe("#Resolve", func(s *testcase.Spec) {
		id := let.Var(s, func(t *testcase.T) workflow.PromiseID {
			assert.ErrorIs(t, runtime.Get(t).Execute(t.Context(), process.Get(t)), workflow.Halt{})
			return onlyPromise(t).ID
		})
		result := let.Var(s, func(t *testcase.T) reply { return reply{Answer: "yes"} })
		act := func(t *testcase.T) error {
			return subject.Get(t).Resolve(t.Context(), id.Get(t), result.Get(t))
		}
		changeAfterLookup := func(t *testcase.T, change func()) {
			t.Helper()
			_ = id.Get(t) // Create the pending promise before installing the callback's read hook.
			promises := subject.Get(t)
			promises.Repository = &promiseReadHook{PromiseRepository: promises.Repository, after: change}
			subject.Set(t, promises)
		}
		queue.EagerLoading(s)

		s.Test("an identical delivery schedules the same owner again", func(t *testcase.T) {
			assert.NoError(t, act(t))
			assert.NoError(t, act(t))
			assert.Equal(t, onlyPromise(t).Result, []any{result.Get(t)})
			calls := queue.Get(t).Requests()
			assert.Equal(t, len(calls), 2)
			for _, call := range calls {
				assert.Equal(t, call.ProcessID, process.Get(t))
			}
		})
		s.Test("a scheduling failure leaves the result ready for redelivery", func(t *testcase.T) {
			rt := runtime.Get(t)
			_ = id.Get(t)
			rt.Queue = nil
			assert.ErrorIs(t, act(t), workflow.ErrFatal)
			assert.Equal(t, onlyPromise(t).Result, []any{result.Get(t)})
			rt.Queue = queue.Get(t)
			assert.NoError(t, act(t))
			assert.Equal(t, len(queue.Get(t).Requests()), 1)
		})
		s.Test("a competing reply cannot overwrite the winner or schedule its own outcome", func(t *testcase.T) {
			promises, ctx, key := subject.Get(t), t.Context(), id.Get(t)
			answers := [2]reply{result.Get(t), {Answer: "no"}}
			var errs [2]error
			testcase.Race(
				func() { errs[0] = promises.Resolve(ctx, key, answers[0]) },
				func() { errs[1] = promises.Resolve(ctx, key, answers[1]) },
			)
			winner := 0
			if errs[0] != nil {
				winner = 1
			}
			assert.NoError(t, errs[winner])
			loser := 1 - winner
			if errors.Is(errs[loser], workflow.ErrAlreadyRunningProcess) {
				errs[loser] = promises.Resolve(ctx, key, answers[loser])
			}
			assert.ErrorIs(t, errs[loser], workflow.ErrPromiseAlreadySettled)
			assert.Equal(t, onlyPromise(t).Result, []any{answers[winner]})
			assert.Equal(t, len(queue.Get(t).Requests()), 1)
		})
		s.When("Runtime is omitted", func(s *testcase.Spec) {
			subject.Let(s, withoutRuntime)
			s.Then("the result is saved for manual resumption without scheduling the process", func(t *testcase.T) {
				assert.NoError(t, act(t))
				assert.NoError(t, act(t))
				assert.Equal(t, onlyPromise(t), workflow.Promise{ID: id.Get(t), ProcessID: process.Get(t), State: workflow.PromiseResolved, Result: []any{result.Get(t)}})
				assert.Empty(t, queue.Get(t).Requests())

				rt, pid := runtime.Get(t), process.Get(t)
				assert.NoError(t, rt.Execute(t.Context(), pid))
				assert.Equal[any](t, getVar(t, *rt, pid, "reply"), result.Get(t))
			})
			s.And("the promise was already rejected", func(s *testcase.Spec) {
				cause := let.Error(s)
				s.Before(func(t *testcase.T) {
					assert.Must(t).NoError(subject.Get(t).Reject(t.Context(), id.Get(t), cause.Get(t)))
				})
				s.Then("a conflicting result leaves the rejection unchanged", func(t *testcase.T) {
					assert.ErrorIs(t, act(t), workflow.ErrPromiseAlreadySettled)
					message := cause.Get(t).Error()
					assert.Equal(t, onlyPromise(t), workflow.Promise{ID: id.Get(t), ProcessID: process.Get(t), State: workflow.PromiseRejected, Error: message})
					assert.Empty(t, queue.Get(t).Requests())
				})
			})
		})
		s.When("the ID is unknown", func(s *testcase.Spec) {
			id.LetValue(s, "unknown")
			s.Then("nothing is created or scheduled", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), crud.ErrNotFound)
				assert.Empty(t, allPromises(t))
				assert.Empty(t, queue.Get(t).Requests())
			})
		})
		s.When("the stored state is unknown", func(s *testcase.Spec) {
			s.Before(func(t *testcase.T) {
				_ = id.Get(t)
				promise := onlyPromise(t)
				promise.State = "unknown"
				assert.Must(t).NoError(repository.Get(t).Update(t.Context(), &promise))
			})
			s.Then("a callback cannot overwrite the record or wake the owner", func(t *testcase.T) {
				before := onlyPromise(t)
				assert.ErrorIs(t, act(t), workflow.ErrFatal)
				assert.Equal(t, onlyPromise(t), before)
				assert.Empty(t, queue.Get(t).Requests())
			})
		})
		s.When("the promise disappears before the callback acquires the lock", func(s *testcase.Spec) {
			s.Before(func(t *testcase.T) {
				changeAfterLookup(t, func() {
					assert.Must(t).NoError(repository.Get(t).DeleteByID(t.Context(), id.Get(t)))
				})
			})
			s.Then("it does not recreate the promise or schedule its former owner", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), crud.ErrNotFound)
				assert.Empty(t, allPromises(t))
				assert.Empty(t, queue.Get(t).Requests())
			})
		})
		s.When("the promise changes owner before the callback acquires the lock", func(s *testcase.Spec) {
			owner := wftest.LetProcessID(s)
			s.Before(func(t *testcase.T) {
				changeAfterLookup(t, func() {
					promise := onlyPromise(t)
					promise.ProcessID = owner.Get(t)
					assert.Must(t).NoError(repository.Get(t).Update(t.Context(), &promise))
				})
			})
			s.Then("it does not settle under the wrong lock or schedule either owner", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), workflow.ErrFatal)
				assert.Equal(t, onlyPromise(t), workflow.Promise{ID: id.Get(t), ProcessID: owner.Get(t), State: workflow.PromisePending})
				assert.Empty(t, queue.Get(t).Requests())
			})
		})
		s.When("the configured runtime has no process locks", func(s *testcase.Spec) {
			s.Before(func(t *testcase.T) {
				_ = id.Get(t)
				runtime.Get(t).Locks = nil
			})
			s.Then("it does not fall back to an unlocked update", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), workflow.ErrFatal)
				assert.Equal(t, onlyPromise(t).State, workflow.PromisePending)
				assert.Empty(t, queue.Get(t).Requests())
			})
		})
		s.When("another execution still owns the process lock", func(s *testcase.Spec) {
			s.Before(func(t *testcase.T) {
				_ = id.Get(t)
				lock := runtime.Get(t).Locks.LockerFor(process.Get(t))
				ctx, acquired, err := lock.TryLock(t.Context())
				assert.NoError(t, err)
				assert.True(t, acquired)
				t.Defer(lock.Unlock, ctx)
			})
			s.Then("the caller can retry without a partial update", func(t *testcase.T) {
				assert.ErrorIs(t, act(t), workflow.ErrAlreadyRunningProcess)
				assert.Equal(t, onlyPromise(t).State, workflow.PromisePending)
				assert.Empty(t, queue.Get(t).Requests())
			})
		})
	})

	s.Test("Make returns the promise at the time of the call, not a live view", func(t *testcase.T) {
		promises, pid := subject.Get(t), wftest.MakeProcessID(t)
		ctx := wftest.WithProcessID(t.Context(), pid)
		pending, err := promises.Make(ctx, nil)
		assert.NoError(t, err)
		assert.Equal(t, pending, onlyPromise(t))
		assert.NotEmpty(t, pending.ID)
		assert.Equal(t, pending.ProcessID, pid)
		assert.Equal(t, pending.State, workflow.PromisePending)
		assertPromiseError(t, pending, workflow.Halt{})

		assert.NoError(t, promises.Resolve(t.Context(), pending.ID, "yes", true))
		assert.Equal[error](t, pending.Result0(), workflow.Halt{}, "reading a snapshot must not poll storage")
		resolved, err := promises.Make(ctx, nil)
		assert.NoError(t, err)
		assert.NoError(t, resolved.Err())
		assert.Equal(t, resolved, onlyPromise(t))
		assert.Equal(t, resolved.ID, pending.ID)
		assert.Equal(t, resolved.State, workflow.PromiseResolved)
		assert.Equal(t, resolved.Result, []any{"yes", true})
		resolved.Result[0] = "changed"
		replayed, err := promises.Make(ctx, nil)
		assert.NoError(t, err)
		assert.Equal(t, replayed.Result, []any{"yes", true})
	})
	s.Test("a rejected promise exposes the same failure through its fields and result methods", func(t *testcase.T) {
		promises := subject.Get(t)
		ctx := wftest.WithProcessID(t.Context(), wftest.MakeProcessID(t))
		pending, err := promises.Make(ctx, nil)
		assert.NoError(t, err)
		cause := t.Random.Error()
		assert.NoError(t, promises.Reject(t.Context(), pending.ID, cause))
		promise, err := promises.Make(ctx, nil)
		assert.NoError(t, err, "loading a rejection is not a failure of Make")
		assert.Equal(t, promise, onlyPromise(t))
		assert.Equal(t, promise.State, workflow.PromiseRejected)
		assert.Equal(t, promise.Error, cause.Error())
		assertPromiseError(t, promise, workflow.ErrPromiseRejected{ID: pending.ID, Message: cause.Error()})
	})
	s.Test("Make returns a lookup failure separately from the promise", func(t *testcase.T) {
		ctx, cancel := context.WithCancel(wftest.WithProcessID(t.Context(), wftest.MakeProcessID(t)))
		cancel()
		promise, err := subject.Get(t).Make(ctx, nil)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, promise, workflow.Promise{})
		assert.Empty(t, allPromises(t))
	})
	s.Test("cancellation between lookup and creation neither dispatches nor saves a pending promise", func(t *testcase.T) {
		promises := subject.Get(t)
		ctx, cancel := context.WithCancel(wftest.WithProcessID(t.Context(), wftest.MakeProcessID(t)))
		defer cancel()
		promises.Repository = &promiseReadHook{PromiseRepository: promises.Repository, after: cancel}
		promise, err := promises.Make(ctx, func(context.Context, workflow.PromiseID) error {
			t.Fatal("dispatch must not run when creation fails")
			return nil
		})
		assert.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, promise, workflow.Promise{})
		assert.Empty(t, allPromises(t))
	})
	s.Test("Make requires a non-zero process ID before creating a promise", func(t *testcase.T) {
		promises := subject.Get(t)
		_, err := promises.Make(t.Context(), nil)
		assert.ErrorIs(t, err, workflow.ErrFatal)
		ctx := wftest.WithProcessID(t.Context(), workflow.ProcessID{})
		_, err = promises.Make(ctx, nil)
		assert.ErrorIs(t, err, workflow.ErrZeroProcessID)
		assert.Empty(t, allPromises(t))
	})
	s.When("the repository is missing", func(s *testcase.Spec) {
		subject.Let(s, func(t *testcase.T) workflow.Promises { return workflow.Promises{Runtime: runtime.Get(t)} })
		s.Then("neither creation nor settlement can succeed", func(t *testcase.T) {
			promises := subject.Get(t)
			ctx := wftest.WithProcessID(t.Context(), wftest.MakeProcessID(t))
			_, err := promises.Make(ctx, nil)
			assert.ErrorIs(t, err, workflow.ErrFatal)
			assert.ErrorIs(t, promises.Resolve(ctx, "unknown"), workflow.ErrFatal)
			assert.ErrorIs(t, promises.Reject(ctx, "unknown", t.Random.Error()), workflow.ErrFatal)
		})
	})
	s.Test("promise identity preserves process and path boundaries, ignoring scope flags", func(t *testcase.T) {
		promises := subject.Get(t)
		ctx := wftest.WithProcessID(t.Context(), uuid.MustParse("018f0000-0000-7000-8000-000000000001"))
		open := func(ctx context.Context) {
			promise, err := promises.Make(ctx, nil)
			assert.NoError(t, err)
			assert.ErrorIs(t, promise.Result0(), workflow.Halt{})
		}
		open(workflow.WithName(ctx, "a/b"))
		open(workflow.WithVarScope(ctx, "a/b"))
		assert.Equal(t, onlyPromise(t).ID, "940bf70893b014d518374272afba341ca5dfa8e958156c3b1a5aba8bce2018a3")
		open(workflow.WithName(workflow.WithName(ctx, "a"), "b"))
		open(workflow.WithName(wftest.WithProcessID(ctx, wftest.MakeProcessID(t)), "a/b"))
		assert.Equal(t, len(allPromises(t)), 3)
	})
}

// Run a competing change between a lookup and the next operation without relying on goroutine timing.
type promiseReadHook struct {
	workflow.PromiseRepository
	after func()
}

func (r *promiseReadHook) FindByID(ctx context.Context, id workflow.PromiseID) (workflow.Promise, bool, error) {
	promise, found, err := r.PromiseRepository.FindByID(ctx, id)
	if after := r.after; after != nil {
		r.after = nil
		after()
	}
	return promise, found, err
}

// In particular, Halt must reach the runtime unwrapped, even when the tuple length would be wrong.
func assertPromiseError(t testing.TB, p workflow.Promise, want error) {
	t.Helper()
	assert.Equal(t, p.Err(), want)
	assert.Equal(t, p.Result0(), want)
	_, err := p.Result1[string]()
	assert.Equal(t, err, want)
	_, _, err = p.Result2[string, int]()
	assert.Equal(t, err, want)
	_, _, _, err = p.Result3[string, int, bool]()
	assert.Equal(t, err, want)
	_, _, _, _, err = p.Result4[string, int, bool, string]()
	assert.Equal(t, err, want)
	_, _, _, _, _, err = p.Result5[string, int, bool, string, int]()
	assert.Equal(t, err, want)
	dst := "unchanged"
	assert.Equal(t, p.Scan(&dst), want)
	assert.Equal(t, dst, "unchanged")
}

func TestPromiseState(t *testing.T) {
	s := testcase.NewSpec(t)
	s.Test("the registered states have stable storage values", func(t *testcase.T) {
		assert.Equal(t, workflow.PromisePending, "pending")
		assert.Equal(t, workflow.PromiseResolved, "resolved")
		assert.Equal(t, workflow.PromiseRejected, "rejected")
		assert.ContainsExactly(t, []workflow.PromiseState{"pending", "resolved", "rejected"}, enum.Values[workflow.PromiseState]())
	})
	s.Test("a missing or unknown state is not valid", func(t *testcase.T) {
		for _, state := range []workflow.PromiseState{"", "unknown"} {
			assert.ErrorIs(t, enum.Validate(state), enum.ErrInvalid)
			assert.ErrorIs(t, (workflow.Promise{State: state}).Err(), workflow.ErrFatal)
		}
	})
}

func TestPromise(t *testing.T) {
	s := testcase.NewSpec(t)
	output := let.Var(s, func(t *testcase.T) []any { return []any{"yes", true, nil} })
	subject := let.Var(s, func(t *testcase.T) workflow.Promise {
		return workflow.Promise{State: workflow.PromiseResolved, Result: output.Get(t)}
	})

	s.Test("Err accepts any resolved tuple while Result0 requires no outputs", func(t *testcase.T) {
		assert.NoError(t, subject.Get(t).Err())
		assert.ErrorIs(t, subject.Get(t).Result0(), workflow.ErrFatal)
	})
	s.Test("three ordered outputs can include an untyped nil", func(t *testcase.T) {
		answer, approved, note, err := subject.Get(t).Result3[string, bool, *string]()
		assert.NoError(t, err)
		assert.Equal(t, answer, "yes")
		assert.True(t, approved)
		assert.Nil(t, note)
	})
	s.Test("wrong tuple length is fatal", func(t *testcase.T) {
		value, err := subject.Get(t).Result1[string]()
		assert.ErrorIs(t, err, workflow.ErrFatal)
		assert.Empty(t, value)
	})
	s.Test("a wrong type returns only zero values, not a partially unpacked tuple", func(t *testcase.T) {
		answer, approved, note, err := subject.Get(t).Result3[string, bool, string]()
		assert.ErrorIs(t, err, workflow.ErrFatal)
		assert.Contains(t, err.Error(), "output #2")
		assert.Empty(t, answer)
		assert.False(t, approved)
		assert.Empty(t, note)
	})
	s.When("a promise resolves without outputs", func(s *testcase.Spec) {
		output.LetValue(s, nil)
		s.Then("Result0 succeeds but a single nullable output is still missing", func(t *testcase.T) {
			promise := subject.Get(t)
			assert.NoError(t, promise.Result0())
			_, err := promise.Result1[any]()
			assert.ErrorIs(t, err, workflow.ErrFatal)
		})
	})
	s.When("there is only a nil output", func(s *testcase.Spec) {
		output.Let(s, func(t *testcase.T) []any { return []any{nil} })
		s.Then("it is one nullable value, not an empty tuple", func(t *testcase.T) {
			r := subject.Get(t)
			assert.ErrorIs(t, r.Result0(), workflow.ErrFatal)
			value, err := r.Result1[any]()
			assert.NoError(t, err)
			assert.Nil(t, value)
		})
	})
	s.When("a tuple has two values", func(s *testcase.Spec) {
		output.Let(s, func(t *testcase.T) []any { return []any{"yes", true} })
		s.Then("Result2 preserves their order and types", func(t *testcase.T) {
			answer, approved, err := subject.Get(t).Result2[string, bool]()
			assert.NoError(t, err)
			assert.Equal(t, answer, "yes")
			assert.True(t, approved)
		})
	})
	s.When("a tuple has four values", func(s *testcase.Spec) {
		output.Let(s, func(t *testcase.T) []any { return []any{"ok", false, 42, "last"} })
		s.Then("Result4 unpacks them in order", func(t *testcase.T) {
			a, b, c, d, err := subject.Get(t).Result4[string, bool, int, string]()
			assert.NoError(t, err)
			assert.Equal(t, []any{a, b, c, d}, output.Get(t))
		})
	})
	s.When("a tuple has five values", func(s *testcase.Spec) {
		output.Let(s, func(t *testcase.T) []any { return []any{"ok", true, 42, "next", 3.5} })
		s.Then("Result5 unpacks them in order", func(t *testcase.T) {
			a, b, c, d, e, err := subject.Get(t).Result5[string, bool, int, string, float64]()
			assert.NoError(t, err)
			assert.Equal(t, []any{a, b, c, d, e}, output.Get(t))
		})
		s.Then("a mismatch in the last output leaves all five results at zero", func(t *testcase.T) {
			a, b, c, d, e, err := subject.Get(t).Result5[string, bool, int, string, int]()
			assert.ErrorIs(t, err, workflow.ErrFatal)
			assert.Equal(t, []any{a, b, c, d, e}, []any{"", false, 0, "", 0})
		})
	})
	s.When("a tuple has more than five values", func(s *testcase.Spec) {
		output.Let(s, func(t *testcase.T) []any { return []any{"ok", false, 42, "next", 3.5, "last"} })
		s.Then("Scan unpacks it into caller-provided destinations", func(t *testcase.T) {
			var a, d, f string
			var b bool
			var c int
			var e float64
			assert.NoError(t, subject.Get(t).Scan(&a, &b, &c, &d, &e, &f))
			assert.Equal(t, []any{a, b, c, d, e, f}, output.Get(t))
		})
	})
	s.Test("invalid destinations and incompatible values leave all destinations unchanged", func(t *testcase.T) {
		r := subject.Get(t)
		for _, invalid := range []any{nil, false, (*bool)(nil), new(string)} {
			first := "original"
			assert.ErrorIs(t, r.Scan(&first, invalid, new(any)), workflow.ErrFatal)
			assert.Equal(t, first, "original")
		}
	})
	s.When("the stored state is unknown", func(s *testcase.Spec) {
		subject.Let(s, func(t *testcase.T) workflow.Promise { return workflow.Promise{State: "unknown"} })
		s.Then("it reports a fatal error instead of halting or returning a successful empty tuple", func(t *testcase.T) {
			assert.ErrorIs(t, subject.Get(t).Result0(), workflow.ErrFatal)
		})
	})
}

func TestPromiseRepository(t *testing.T) {
	repo := memory.NewRepository[workflow.Promise, workflow.PromiseID](memory.NewMemory())
	repo.ExpectID = true
	wfcontract.PromiseRepository(repo).Test(t)
}
