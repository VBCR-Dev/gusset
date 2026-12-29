// Package ipc is Gusset's Phase 4 out-of-process crash-isolation runtime
// (docs/ipc.md). It serves the same Handle contract (Call, Submit, Wait,
// Discard, Close, plus NewBuffer, CallBuffer, WaitBuffer over POSIX
// shared-memory segments) from a supervised child worker process so uncatchable
// faults (GPU driver resets, OOM SIGKILL, SIGABRT, wedged GPU kernels, or
// parked drop threads) terminate only the worker process and never the Go host.
//
// Control telemetry (host heap, Metal VRAM, wgpu residency, parked drop counts)
// streams on a dedicated control pipe independent of the blocking data pipe,
// enabling memory admission control and proactive worker recycling.
package ipc

import "github.com/bharathvbcr/gusset/internal/ipccore"

const (
	protocolVersion  = 3
	maxInlineInput   = ipccore.InProcInlineLimit
	maxRequestFrame  = ipccore.MaxJSONRequestFrame
	maxResponseFrame = ipccore.MaxJSONResponseFrame
	maxControlFrame  = ipccore.MaxJSONControlFrame
)

// Telemetry is one periodic memory and liveness snapshot streamed from the
// worker over the dedicated control pipe (EnvControlFD).
type Telemetry = ipccore.Telemetry

// Internal wire aliases backed by internal/ipccore.
type (
	request   = ipccore.Request
	response  = ipccore.Response
	wireError = ipccore.WireError
)

const kindClosed = ipccore.KindClosed

var (
	encodeError = ipccore.EncodeError
	writeFrame  = ipccore.WriteJSONFrame
	readFrame   = ipccore.ReadJSONFrame
	localBusy   = ipccore.LocalBusy
)
