package harness

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestStackTeardownDeadline checks that a teardown whose context ends midway
// still reports the failures before that point, and how many cleanup steps it
// skipped.
func TestStackTeardownDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	errFirst := errors.New("first teardown failed")
	errSlow := errors.New("slow teardown hit the deadline")
	reached := false

	s := NewStack()
	for _, f := range []func(context.Context) error{
		func(context.Context) error { reached = true; return nil },
		func(context.Context) error { cancel(); return errSlow },
		func(context.Context) error { return errFirst },
	} {
		if err := s.Add(f); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}

	err := s.Teardown(ctx)
	for _, want := range []error{errFirst, errSlow, context.Canceled} {
		if !errors.Is(err, want) {
			t.Errorf("Teardown() = %v, want it to wrap %v", err, want)
		}
	}
	if err != nil && !strings.Contains(err.Error(), "1 of 3 cleanup steps skipped") {
		t.Errorf("Teardown() = %v, want it to count the 1 step skipped", err)
	}
	if reached {
		t.Error("Teardown ran a cleanup step after its context ended")
	}
}

// TestStackTeardownCanceled checks that a teardown whose context has already
// ended skips every cleanup step and says so.
func TestStackTeardownCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ran := 0
	s := NewStack()
	for range 2 {
		if err := s.Add(func(context.Context) error { ran++; return nil }); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}

	err := s.Teardown(ctx)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "2 of 2 cleanup steps skipped") {
		t.Errorf("Teardown() = %v, want 2 of 2 cleanup steps skipped wrapping %v", err, context.Canceled)
	}
	if ran != 0 {
		t.Errorf("Teardown ran %d cleanup steps after its context ended", ran)
	}
}
