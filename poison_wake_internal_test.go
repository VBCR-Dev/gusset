package gusset

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ffi"
)

// TestPoisonLearnedOutsideSubmitWakesParkedSubmitters covers the paths that
// learn a handle is poisoned without going through submitInput or drainPipe:
// NewBuffer (which allocates without taking a permit), Cancel, and a spilled
// Call whose buffer allocation fails after acquiring a permit. Each must wake
// a parked Submit, not only mark the handle (I2).
func TestPoisonLearnedOutsideSubmitWakesParkedSubmitters(t *testing.T) {
	poisoned := &Error{Code: ErrPoisoned.Code, Msg: "injected poison"}
	for _, tc := range []struct {
		name    string
		trigger func(t *testing.T, h *Handle)
	}{
		{"NewBuffer", func(t *testing.T, h *Handle) {
			orig := bufAllocFn
			bufAllocFn = func(ffi.Handle, int) (uint64, []byte, error) { return 0, nil, poisoned }
			defer func() { bufAllocFn = orig }()
			if _, err := h.NewBuffer(MaxInlineBytes + 1); !errors.Is(err, ErrPoisoned) {
				t.Fatalf("NewBuffer = %v, want ErrPoisoned", err)
			}
		}},
		{"Cancel", func(t *testing.T, h *Handle) {
			orig := cancelFn
			cancelFn = func(ffi.Handle, uint64) error { return poisoned }
			defer func() { cancelFn = orig }()
			const live = 1 << 40 // never issued here; registered so Cancel reaches Rust
			h.state.mu.Lock()
			h.state.semTickets[live] = struct{}{}
			h.state.mu.Unlock()
			err := h.Cancel(live)
			h.state.mu.Lock()
			delete(h.state.semTickets, live)
			h.state.mu.Unlock()
			if !errors.Is(err, ErrPoisoned) {
				t.Fatalf("Cancel = %v, want ErrPoisoned", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := Open(WithPoolSize(1), WithMaxUncollected(1), WithDiagnosticEngine())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer h.Close()
			if _, err := h.Submit(context.Background(), []byte{0, 1}); err != nil {
				t.Fatalf("Submit: %v", err)
			}
			eventually(t, "first completion stored uncollected", func() bool {
				h.state.mu.Lock()
				defer h.state.mu.Unlock()
				return len(h.state.completed) == 1 && len(h.state.sem) == 0
			})
			done := make(chan error, 1)
			go func() {
				_, err := h.Submit(context.Background(), []byte{0, 2})
				done <- err
			}()
			time.Sleep(50 * time.Millisecond)
			tc.trigger(t, h)
			select {
			case err := <-done:
				if !errors.Is(err, ErrPoisoned) {
					t.Fatalf("parked Submit = %v, want ErrPoisoned", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("parked Submit was not woken by the poison")
			}
		})
	}

	// Spilled Call acquires a pool permit before calling bufAllocFn. When its
	// bufAllocFn learns the handle is poisoned, it must latch poison and wake
	// any Submit parked on s.sem.
	t.Run("spilled Call", func(t *testing.T) {
		h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer h.Close()

		orig := bufAllocFn
		inAlloc := make(chan struct{})
		releaseAlloc := make(chan struct{})
		bufAllocFn = func(ffi.Handle, int) (uint64, []byte, error) {
			close(inAlloc)
			<-releaseAlloc
			return 0, nil, poisoned
		}
		defer func() { bufAllocFn = orig }()

		spillDone := make(chan error, 1)
		go func() {
			_, err := h.Call(context.Background(), make([]byte, MaxInlineBytes+1))
			spillDone <- err
		}()
		<-inAlloc

		// The single pool permit is held by the spilled Call; Submit parks on s.sem.
		submitDone := make(chan error, 1)
		go func() {
			_, err := h.Submit(context.Background(), []byte{0, 2})
			submitDone <- err
		}()
		time.Sleep(50 * time.Millisecond)
		close(releaseAlloc)

		if err := <-spillDone; !errors.Is(err, ErrPoisoned) {
			t.Fatalf("spilled Call = %v, want ErrPoisoned", err)
		}
		select {
		case err := <-submitDone:
			if !errors.Is(err, ErrPoisoned) {
				t.Fatalf("parked Submit = %v, want ErrPoisoned", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("parked Submit was not woken by spilled Call poison")
		}
	})
}

// Poison refuses new work; it does not change what a ticket is. A Wait or
// Discard of a ticket the handle does not hold is a caller's bookkeeping error
// and says so, before and after the panic (I2).
func TestPoisonedHandle_UnknownTicketIsStillUnknown(t *testing.T) {
	h, err := Open(WithPoolSize(1), WithDiagnosticEngine())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	spent, err := h.Submit(ctx, []byte{1}) // mode 1 panics
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, err := h.Wait(ctx, spent); !errors.Is(err, ErrPanic) {
		t.Fatalf("Wait = %v, want ErrPanic", err)
	}
	if _, err := h.Submit(ctx, []byte{0}); !errors.Is(err, ErrPoisoned) {
		t.Fatalf("Submit after the panic = %v, want ErrPoisoned", err)
	}
	for name, ticket := range map[string]uint64{"never issued": 1 << 40, "spent": spent} {
		if _, err := h.Wait(ctx, ticket); !errors.Is(err, ErrUnknownTicket) {
			t.Errorf("Wait(%s) = %v, want ErrUnknownTicket", name, err)
		}
		if _, err := h.WaitBuffer(ctx, ticket); !errors.Is(err, ErrUnknownTicket) {
			t.Errorf("WaitBuffer(%s) = %v, want ErrUnknownTicket", name, err)
		}
		if err := h.Discard(ticket); !errors.Is(err, ErrUnknownTicket) {
			t.Errorf("Discard(%s) = %v, want ErrUnknownTicket", name, err)
		}
	}
}
