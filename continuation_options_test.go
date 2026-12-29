package gusset_test

import (
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset"
)

func TestOptions_ContinuationLimitsValidation(t *testing.T) {
	t.Run("negative max continuations refused", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithMaxContinuations(-1))
		if err == nil {
			_ = h.Close()
			t.Fatal("expected ErrBadArg for negative WithMaxContinuations")
		}
		if !errors.Is(err, gusset.ErrBadArg) {
			t.Fatalf("got %v, want ErrBadArg", err)
		}
	})

	t.Run("excessive max continuations refused", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithMaxContinuations(gusset.MaxContinuations + 1))
		if err == nil {
			_ = h.Close()
			t.Fatal("expected ErrBadArg for excessive WithMaxContinuations")
		}
		if !errors.Is(err, gusset.ErrBadArg) {
			t.Fatalf("got %v, want ErrBadArg", err)
		}
	})

	t.Run("negative continuation TTL refused", func(t *testing.T) {
		h, err := gusset.Open(gusset.WithContinuationTTL(-time.Second))
		if err == nil {
			_ = h.Close()
			t.Fatal("expected ErrBadArg for negative WithContinuationTTL")
		}
		if !errors.Is(err, gusset.ErrBadArg) {
			t.Fatalf("got %v, want ErrBadArg", err)
		}
	})

	t.Run("valid limits and defaults accepted", func(t *testing.T) {
		h, err := gusset.Open(
			gusset.WithPoolSize(1),
			gusset.WithMaxContinuations(16),
			gusset.WithContinuationTTL(5*time.Second),
		)
		if err != nil {
			t.Fatalf("Open with valid continuation options failed: %v", err)
		}
		defer h.Close()

		// Zero token and unknown token are idempotent no-ops.
		if err := h.CancelContinuation(0); err != nil {
			t.Fatalf("CancelContinuation(0) = %v, want nil", err)
		}
		if err := h.CancelContinuation(999999); err != nil {
			t.Fatalf("CancelContinuation(999999) = %v, want nil", err)
		}
		_ = gusset.Stats().LiveContinuations
	})

	t.Run("zero defaults accepted", func(t *testing.T) {
		h, err := gusset.Open(
			gusset.WithPoolSize(1),
			gusset.WithMaxContinuations(0),
			gusset.WithContinuationTTL(0),
		)
		if err != nil {
			t.Fatalf("Open with zero continuation defaults failed: %v", err)
		}
		_ = h.Close()
	})
}

func TestHandle_CancelContinuationNilAndClosed(t *testing.T) {
	var nilHandle *gusset.Handle
	if err := nilHandle.CancelContinuation(1); !errors.Is(err, gusset.ErrNilHandle) {
		t.Fatalf("nil Handle.CancelContinuation = %v, want ErrNilHandle", err)
	}

	h, err := gusset.Open(gusset.WithPoolSize(1))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := h.CancelContinuation(1); !errors.Is(err, gusset.ErrClosed) {
		t.Fatalf("closed Handle.CancelContinuation = %v, want ErrClosed", err)
	}
}
