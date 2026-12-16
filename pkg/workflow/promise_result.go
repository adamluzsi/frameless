package workflow

import (
	"reflect"

	"go.llib.dev/frameless/pkg/reflectkit"
)

// Err returns [Halt] while pending or [ErrPromiseRejected] after rejection.
// It returns nil for any resolved tuple, unlike [Promise.Result0], which also
// checks that the tuple is empty.
func (p Promise) Err() error {
	switch p.State {
	case PromisePending:
		return Halt{}
	case PromiseResolved:
		return nil
	case PromiseRejected:
		return ErrPromiseRejected{ID: p.ID, Message: p.Error}
	default:
		return ErrFatal.F("promise %q has unknown state %q", p.ID, p.State)
	}
}

// Result0 expects successful completion without output values.
func (p Promise) Result0() error {
	return p.Scan()
}

// Result1 expects one output value.
func (p Promise) Result1[A any]() (a A, err error) {
	err = p.Scan(&a)
	return
}

// Result2 expects two output values, in order.
func (p Promise) Result2[A, B any]() (a A, b B, err error) {
	err = p.Scan(&a, &b)
	return
}

// Result3 expects three output values, in order.
func (p Promise) Result3[A, B, C any]() (a A, b B, c C, err error) {
	err = p.Scan(&a, &b, &c)
	return
}

// Result4 expects four output values, in order.
func (p Promise) Result4[A, B, C, D any]() (a A, b B, c C, d D, err error) {
	err = p.Scan(&a, &b, &c, &d)
	return
}

// Result5 expects five output values, in order.
func (p Promise) Result5[A, B, C, D, E any]() (a A, b B, c C, d D, e E, err error) {
	err = p.Scan(&a, &b, &c, &d, &e)
	return
}

// Scan unpacks a tuple of any length into non-nil pointers. All outputs must
// be assignable to their destinations; a mismatch leaves every destination alone.
func (p Promise) Scan(dest ...any) error {
	if err := p.Err(); err != nil {
		return err
	}
	if len(p.Result) != len(dest) {
		return ErrFatal.F("promise result: got %d outputs, want %d", len(p.Result), len(dest))
	}
	values := make([]reflect.Value, len(dest))
	for i, ptr := range dest {
		dst := reflect.ValueOf(ptr)
		if dst.Kind() != reflect.Pointer || dst.IsNil() {
			return ErrFatal.F("promise result: destination #%d must be a non-nil pointer", i)
		}
		target := dst.Type().Elem()
		v := reflect.ValueOf(p.Result[i])
		if !v.IsValid() && reflectkit.IsNilable(target.Kind()) {
			v = reflect.Zero(target)
		}
		if !v.IsValid() || !v.Type().AssignableTo(target) {
			return ErrFatal.F("promise result: output #%d has type %T, want %s", i, p.Result[i], target)
		}
		values[i] = v
	}
	for i, ptr := range dest {
		reflect.ValueOf(ptr).Elem().Set(values[i])
	}
	return nil
}
