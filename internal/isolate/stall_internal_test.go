//go:build unix

package isolate

import (
	"testing"
	"time"

	"github.com/bharathvbcr/gusset/internal/ipccore"
)

// stallProc is a Proc with only what judgeStallLocked reads: a supervisor
// signal, a stall bound and a two-permit pool. No worker runs.
func stallProc(stall time.Duration) *Proc {
	return &Proc{Proc: &ipccore.Proc{
		Sem:     make(chan struct{}, 2),
		Tickets: make(map[uint64]*ticketState),
		Retire:  make(chan struct{}, 1),
		Stall:   stall,
	}}
}

// strand records a ticket whose caller gave up and sent the cancel frame,
// then runs the judgement as Wait does after abandoning it.
func (p *Proc) strand(id uint64) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	p.Tickets[id] = &ticketState{Cancelled: true}
	p.JudgeStallLocked()
}

// answer delivers a frame for a stranded ticket, as the reader does.
func (p *Proc) answer(id uint64) {
	p.Mu.Lock()
	delete(p.Tickets, id)
	p.Mu.Unlock()
	p.Frames.Add(1)
}

func retired(p *Proc, within time.Duration) bool {
	select {
	case <-p.Retire:
		return true
	case <-time.After(within):
		return false
	}
}

// A frame inside the window restarts the judgement (Policy.StallTimeout). If
// the permits are all stranded again when the timer fires, nothing else can
// re-arm it: no Submit gets a permit, so no Wait can abandon. The timer must
// judge again itself, or the generation is never retired.
func TestStall_StrandedAgainInsideTheWindowIsStillRetired(t *testing.T) {
	const stall = 50 * time.Millisecond
	p := stallProc(stall)
	p.strand(1)
	p.strand(2) // every permit stranded: the timer is armed

	time.Sleep(stall / 5)
	p.answer(1) // a slow job answers inside the window...
	p.strand(3) // ...and the next one wedges, while the timer is still pending

	if !retired(p, 20*stall) {
		p.Mu.Lock()
		armed, stalled := p.StallArmed, p.StalledLocked()
		p.Mu.Unlock()
		t.Fatalf("not retired %v after the permits were stranded again (stall %v); stalled=%v armed=%v", 20*stall, stall, stalled, armed)
	}
	if got := p.RetireReason(); got != "unresponsive" {
		t.Fatalf("retire cause = %q; want unresponsive", got)
	}
}

// A worker that keeps answering is not retired, however long it takes: each
// window that sees a frame and a free permit ends the judgement.
func TestStall_AnsweredInsideTheWindowIsNotRetired(t *testing.T) {
	const stall = 50 * time.Millisecond
	p := stallProc(stall)
	p.strand(1)
	p.strand(2)

	time.Sleep(stall / 5)
	p.answer(1)

	if retired(p, 6*stall) {
		t.Fatal("a generation that answered and has a free permit was retired")
	}
	p.Mu.Lock()
	armed := p.StallArmed
	p.Mu.Unlock()
	if armed {
		t.Fatal("the judgement is still armed with a permit free")
	}
}

// A worker that answers one stranded ticket per window while callers keep
// giving up is making progress: the judgement re-arms and does not retire.
func TestStall_ProgressEveryWindowIsNotRetired(t *testing.T) {
	const stall = 60 * time.Millisecond
	p := stallProc(stall)
	p.strand(1)
	p.strand(2)
	next := uint64(3)
	for range 5 {
		time.Sleep(stall / 2)
		p.answer(next - 2)
		p.strand(next)
		next++
	}
	if retired(p, 0) {
		t.Fatal("a generation answering inside every window was retired")
	}
}

func TestStall_CloseStopsArmedTimerImmediately(t *testing.T) {
	p := stallProc(time.Hour)
	p.ReaderDone = make(chan struct{})
	close(p.ReaderDone)
	p.CloseDone = make(chan struct{})

	p.strand(1)
	p.strand(2)

	p.Mu.Lock()
	timerBefore := p.StallTimer
	armedBefore := p.StallArmed
	p.Mu.Unlock()
	if timerBefore == nil || !armedBefore {
		t.Fatalf("expected armed stallTimer before Close; timer=%v armed=%v", timerBefore, armedBefore)
	}

	if err := p.Close(); err != nil {
		t.Fatalf("Proc.Close = %v", err)
	}

	p.Mu.Lock()
	timerAfter := p.StallTimer
	armedAfter := p.StallArmed
	p.Mu.Unlock()
	if timerAfter != nil || armedAfter {
		t.Fatalf("expected stallTimer nil and stallArmed false after Close; timer=%v armed=%v", timerAfter, armedAfter)
	}
	if retired(p, 20*time.Millisecond) {
		t.Fatal("closed Proc retired after stallTimer should have been stopped")
	}
}

func TestStall_NotifyRetireStopsArmedTimer(t *testing.T) {
	p := stallProc(time.Hour)
	p.strand(1)
	p.strand(2)

	p.Mu.Lock()
	if p.StallTimer == nil {
		p.Mu.Unlock()
		t.Fatal("expected armed stallTimer before retirement")
	}
	p.NotifyRetireLocked("engine poison")
	timerAfter := p.StallTimer
	armedAfter := p.StallArmed
	p.Mu.Unlock()

	if timerAfter != nil || armedAfter {
		t.Fatalf("expected stallTimer nil and stallArmed false after notifyRetireLocked; timer=%v armed=%v", timerAfter, armedAfter)
	}
}
