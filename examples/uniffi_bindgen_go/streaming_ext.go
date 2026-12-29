package uniffi_bindgen_go

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

// Gusset streaming and cooperative-cancellation extension opcodes handled
// alongside the generated upstream UniFFI functions.
const (
	FnExecuteSlowJob          uint8 = 240
	FnStreamBytes             uint8 = 241
	FnStreamWithRetainedState uint8 = 242
	FnSingleShotBytes         uint8 = 243
	FnPanicOnResume           uint8 = 244
)

// Compatibility aliases for MathOperation constants.
const (
	OpAdd      = MathOperationAdd
	OpSubtract = MathOperationSubtract
	OpMultiply = MathOperationMultiply
	OpDivide   = MathOperationDivide
	OpPower    = MathOperationPower
	OpSqrt     = MathOperationSqrt
)

// SlowJobResponse is returned by ExecuteSlowJob.
type SlowJobResponse struct {
	ElapsedMillis int64
	Status        string
}

// ErrDelayOutOfRange is returned by ExecuteSlowJob for a delay whose millisecond
// count does not fit the engine's signed 32-bit field (about 24.8 days).
var ErrDelayOutOfRange = errors.New("uniffi: delay exceeds the engine's 32-bit millisecond range")

func delayMillis(d time.Duration) (int32, error) {
	ms := d.Milliseconds()
	if ms < 0 {
		return 0, nil
	}
	if ms > math.MaxInt32 {
		return 0, fmt.Errorf("%w: %v", ErrDelayOutOfRange, d)
	}
	return int32(ms), nil
}

// ExecuteSlowJob runs a cooperative-cancellation slow job on the Gusset worker pool.
func (c *Client) ExecuteSlowJob(ctx context.Context, delay time.Duration) (*SlowJobResponse, error) {
	ms, err := delayMillis(delay)
	if err != nil {
		return nil, err
	}
	w := NewWriter(8)
	w.WriteUint8(FnExecuteSlowJob)
	w.WriteInt32(ms)
	out, err := c.transport.Call(ctx, w.Bytes())
	if err != nil {
		return nil, err
	}
	r := NewReader(out)
	elapsedMillis, err := r.ReadInt64()
	if err != nil {
		return nil, err
	}
	status, err := r.ReadString()
	if err != nil {
		return nil, err
	}
	return &SlowJobResponse{
		ElapsedMillis: elapsedMillis,
		Status:        status,
	}, nil
}

// StreamBytes streams bounded chunks from Rust via Gusset yield-resume continuations.
func (c *Client) StreamBytes(ctx context.Context, totalBytes int32, chunkSize int32, onChunk func([]byte) error) error {
	ft, ok := c.transport.(FramedTransport)
	if !ok {
		return ErrFramedUnsupported
	}
	w := NewWriter(16)
	w.WriteInt32(totalBytes)
	w.WriteInt32(chunkSize)
	_, err := ft.CallFramed(ctx, FnStreamBytes, w.Bytes(), onChunk)
	return err
}

// StreamWithRetainedState streams bounded chunks while holding tracked Rust continuation state.
func (c *Client) StreamWithRetainedState(ctx context.Context, totalBytes int32, chunkSize int32, retainedBytes int32, onChunk func([]byte) error) error {
	ft, ok := c.transport.(FramedTransport)
	if !ok {
		return ErrFramedUnsupported
	}
	w := NewWriter(16)
	w.WriteInt32(totalBytes)
	w.WriteInt32(chunkSize)
	w.WriteInt32(retainedBytes)
	_, err := ft.CallFramed(ctx, FnStreamWithRetainedState, w.Bytes(), onChunk)
	return err
}

// SingleShotBytes returns a single-turn framed byte payload.
func (c *Client) SingleShotBytes(ctx context.Context, totalBytes int32) ([]byte, error) {
	ft, ok := c.transport.(FramedTransport)
	if !ok {
		return nil, ErrFramedUnsupported
	}
	w := NewWriter(8)
	w.WriteInt32(totalBytes)
	return ft.CallFramed(ctx, FnSingleShotBytes, w.Bytes(), nil)
}

// PanicOnResume yields one chunk and panics on the resumed continuation turn.
func (c *Client) PanicOnResume(ctx context.Context, onChunk func([]byte) error) error {
	ft, ok := c.transport.(FramedTransport)
	if !ok {
		return ErrFramedUnsupported
	}
	_, err := ft.CallFramed(ctx, FnPanicOnResume, nil, onChunk)
	return err
}
