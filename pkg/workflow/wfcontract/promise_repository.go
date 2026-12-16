package wfcontract

import (
	"context"
	"testing"

	"go.llib.dev/frameless/pkg/reflectkit"
	"go.llib.dev/frameless/pkg/workflow"
	"go.llib.dev/frameless/pkg/workflow/wftest"
	"go.llib.dev/frameless/port/contract"
	"go.llib.dev/frameless/port/crud"
	"go.llib.dev/frameless/port/crud/crudcontract"
	"go.llib.dev/testcase"
	"go.llib.dev/testcase/assert"
	"go.llib.dev/testcase/let"
)

// PromiseRepositoryConfig lets an adapter supply its own context.
type PromiseRepositoryConfig struct {
	MakeContext func(testing.TB) context.Context
}

// PromiseRepository checks that a callback and a resumed process can
// immediately observe each other's writes under the caller's promise ID.
func PromiseRepository(subject workflow.PromiseRepository, opts ...PromiseRepositoryConfig) contract.Contract {
	s := testcase.NewSpec(nil)
	cfg := reflectkit.MergeStruct(opts...)
	c := crudcontract.Config[workflow.Promise, workflow.PromiseID]{
		MakeContext: cfg.MakeContext,
		MakeEntity: func(tb testing.TB) workflow.Promise {
			t := testcase.ToT(&tb)
			return workflow.Promise{
				ID:        workflow.PromiseID(t.Random.StringNC(64, "0123456789abcdef")),
				ProcessID: wftest.MakeProcessID(t),
				State:     workflow.PromisePending,
			}
		},
		ChangeEntity: func(_ testing.TB, e *workflow.Promise) {
			e.State = workflow.PromiseResolved
			e.Result = []any{true}
		},
	}
	c.Init()
	testcase.RunSuite(s,
		crudcontract.Creator(subject, c),
		crudcontract.ByIDFinder(subject, c),
		crudcontract.Updater(subject, c),
	)

	pending := let.Var(s, func(t *testcase.T) workflow.Promise {
		want := c.MakeEntity(t)
		e := reflectkit.CloneT(want)
		assert.NoError(t, subject.Create(c.MakeContext(t), &e))
		assert.Equal(t, e.ID, want.ID)
		return want
	})
	settle := func(t *testcase.T, want workflow.Promise) workflow.Promise {
		t.Helper()
		promise := pending.Get(t)
		want.ID, want.ProcessID = promise.ID, promise.ProcessID
		e := reflectkit.CloneT(want)
		assert.NoError(t, subject.Update(c.MakeContext(t), &e))
		assert.Equal(t, e.ID, want.ID)
		return want
	}
	assertVisible := func(t *testcase.T, want workflow.Promise) {
		t.Helper()
		// Even when MakeContext returns the same context, read as a different caller.
		ctx, cancel := context.WithCancel(c.MakeContext(t))
		defer cancel()
		got, found, err := subject.FindByID(ctx, want.ID)
		assert.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, got, want)
	}

	s.Test("Create makes the pending promise immediately visible under the supplied ID", func(t *testcase.T) {
		assertVisible(t, pending.Get(t))
	})
	s.Test("Update distinguishes success with zero outputs from a pending promise", func(t *testcase.T) {
		assertVisible(t, settle(t, workflow.Promise{State: workflow.PromiseResolved}))
	})
	s.Test("Update preserves a single nil output rather than zero outputs", func(t *testcase.T) {
		assertVisible(t, settle(t, workflow.Promise{State: workflow.PromiseResolved, Result: []any{nil}}))
	})
	s.Test("Update preserves the order and types of heterogeneous outputs", func(t *testcase.T) {
		assertVisible(t, settle(t, workflow.Promise{State: workflow.PromiseResolved, Result: []any{"approved", true, nil}}))
	})
	s.Test("Update makes a terminal failure immediately visible to another caller", func(t *testcase.T) {
		assertVisible(t, settle(t, workflow.Promise{State: workflow.PromiseRejected, Error: "expired"}))
	})
	s.Test("Update preserves a failure even when its message is empty", func(t *testcase.T) {
		assertVisible(t, settle(t, workflow.Promise{State: workflow.PromiseRejected}))
	})
	s.Test("a duplicate Create leaves the settled promise unchanged", func(t *testcase.T) {
		want := settle(t, workflow.Promise{State: workflow.PromiseResolved, Result: []any{true}})
		duplicate := c.MakeEntity(t)
		duplicate.ID = want.ID
		assert.ErrorIs(t, subject.Create(c.MakeContext(t), &duplicate), crud.ErrAlreadyExists)
		assertVisible(t, want)
	})

	return s.AsSuite("PromiseRepository")
}
