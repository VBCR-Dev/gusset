package ipc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/bharathvbcr/gusset"
	"github.com/bharathvbcr/gusset/internal/ffi"
	"github.com/bharathvbcr/gusset/internal/wirecheck"
)

// A runtime error matches its sentinel through the kind Rust stamped on it, so
// the kind has to cross the process boundary, and an engine that only copies
// the runtime's words must still match nothing on the host.
func TestWireError_CarriesRuntimeKind(t *testing.T) {
	sentinels := []error{context.Canceled, context.DeadlineExceeded, gusset.ErrShutdown, gusset.ErrShutdownIncomplete}
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"canceled", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_CANCELED, "cancelled: Explicit", "", 0), context.Canceled},
		{"deadline", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_DEADLINE_EXCEEDED, "cancelled: DeadlineExceeded", "", 0), context.DeadlineExceeded},
		{"shutdown", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_SHUTDOWN, "cancelled: Shutdown", "", 0), gusset.ErrShutdown},
		{"shutdown incomplete", ffi.NewError(ffi.FFI_ERR, ffi.FFI_KIND_SHUTDOWN_INCOMPLETE, "budget", "", 0), gusset.ErrShutdownIncomplete},
		{"engine copying the text", &gusset.Error{Code: gusset.ErrGeneric.Code, Msg: "cancelled: Explicit"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := encodeError(tc.err).Decode()
			if !errors.Is(got, gusset.ErrGeneric) {
				t.Errorf("lost the ErrGeneric match: %v", got)
			}
			for _, s := range sentinels {
				if is := errors.Is(got, s); is != (s == tc.want) {
					t.Errorf("errors.Is(%v, %v) = %v", got, s, is)
				}
			}
		})
	}
}

// An engine's own error code has to survive the hop, whatever its value.
func TestWireError_CarriesDomainCode(t *testing.T) {
	for _, code := range []uint32{0, 1, math.MaxUint32} {
		in := &gusset.Error{Code: gusset.ErrGeneric.Code, DomainCode: code, Msg: "engine"}
		got, ok := errors.AsType[*gusset.Error](encodeError(in).Decode())
		if !ok || got.DomainCode != code {
			t.Errorf("DomainCode %d became %+v", code, got)
		}
	}
}

// hop sends err through a response frame, as Serve does.
func hop(t *testing.T, err error) error {
	t.Helper()
	var buf bytes.Buffer
	if werr := writeFrame(&buf, &response{ID: 1, Err: encodeError(err)}, maxResponseFrame); werr != nil {
		t.Fatal(werr)
	}
	var got response
	if rerr := readFrame(bufio.NewReader(&buf), maxResponseFrame, &got); rerr != nil {
		t.Fatal(rerr)
	}
	return got.Err.Decode()
}

// A caller of Proc has to match the same sentinels a caller of Handle does. The
// codec carried only ErrClosed, ErrShutdown and the context errors, and dropped
// even those when the error also wrapped a *gusset.Error.
func TestWireError_CarriesEverySentinel(t *testing.T) {
	wirecheck.Sentinels(t, "../testdata/public_api.txt", hop)
	wirecheck.HostOnly(t, "ErrBudgetExhausted", "ErrMemoryLimit")
}

// The other half of a multi-cause error is the *gusset.Error itself.
func TestWireError_KeepsEngineErrorBesideSentinel(t *testing.T) {
	in := &gusset.Error{Code: gusset.ErrGeneric.Code, DomainCode: 9, Msg: "engine", File: "e.rs", Line: 4}
	got, ok := errors.AsType[*gusset.Error](hop(t, fmt.Errorf("%w: %w", gusset.ErrShutdown, in)))
	if !ok || got.Code != in.Code || got.DomainCode != in.DomainCode || got.Msg != in.Msg || got.File != in.File || got.Line != in.Line {
		t.Fatalf("*gusset.Error became %+v, want %+v", got, in)
	}
}

// A worker built before Sentinels existed sends only the kind, and a newer one
// may send a tag this host does not know.
func TestWireError_DecodesOtherRevisions(t *testing.T) {
	old := (&wireError{Msg: "old worker closed", Kind: kindClosed}).Decode()
	if !errors.Is(old, gusset.ErrClosed) || old.Error() != "old worker closed" {
		t.Errorf("kind without tags decoded as %v", old)
	}
	newer := (&wireError{Msg: "closed", Kind: kindClosed, Sentinels: []string{"from_the_future"}}).Decode()
	if !errors.Is(newer, gusset.ErrClosed) || newer.Error() != "closed" {
		t.Errorf("unknown tag decoded as %v", newer)
	}
}

// The supervisor keeps a ticket that another goroutine is waiting on, but not
// one whose worker answered with ErrTicketBusy: that ticket is spent.
func TestLocalBusyIgnoresAWorkersTicketBusy(t *testing.T) {
	if !localBusy(gusset.ErrTicketBusy) {
		t.Error("Proc's own refusal was not recognised")
	}
	sent := encodeError(gusset.ErrTicketBusy).Decode()
	if !errors.Is(sent, gusset.ErrTicketBusy) || localBusy(sent) {
		t.Errorf("a worker's %v was taken for Proc's own refusal", sent)
	}
}
