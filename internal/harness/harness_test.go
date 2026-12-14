package harness

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestStackTeardownDeadline checks that a teardown whose context ends midway
// still reports the failures before that point, and how many resources it
// never reached.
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
	if err != nil && !strings.Contains(err.Error(), "1 of 3 resources not torn down") {
		t.Errorf("Teardown() = %v, want it to count the 1 resource not reached", err)
	}
	if reached {
		t.Error("Teardown ran a resource after its context ended")
	}
}
