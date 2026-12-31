--------------------------- MODULE HandlePoisoning ---------------------------
(*
 * Formal model of Gusset's cross-language handle poisoning, buffer allocation
 * poison latching (buffer.go), worker panic fallback completion (worker.rs),
 * and permit accounting (submit.go / drain.go / handle.go).
 *
 * Invariants verified:
 *   - NoWorkAfterPoisonLatch (I2 / R10): once Go latches poisoned, no new
 *     allocBuffer or submitInput enters Rust.
 *   - PermitsMatchActiveTickets (I4): held pool permits always equal active
 *     in-flight or uncollected tickets (no stranded permits on worker panic).
 *   - NoDuplicatePublish: each ticket is completed at most once.
 *   - PoisonSignalsStop: poisoning or closing always signals stopCh.
 *
 * Liveness verified:
 *   - EveryInFlightTicketEventuallyCompletes: even when deliver/complete panics,
 *     the fallback panic completion ensures tickets complete or handle closes.
 *   - StopEventuallyWakesAllParkedCallers: parked submitters wake immediately
 *     when stopCh is signaled by poison or close.
 *)

EXTENDS Naturals, FiniteSets

CONSTANTS Tickets, Callers, FAULT_SKIP_POISON_GUARD, FAULT_DUPLICATE_PUBLISH

VARIABLES
    goPoisoned,
    rustPoisoned,
    closed,
    stopSignaled,
    permitsHeld,
    ticketState,
    publishCount,
    callerState,
    enteredRustAfterLatch,
    duplicatePublish

vars == <<goPoisoned, rustPoisoned, closed, stopSignaled, permitsHeld,
          ticketState, publishCount, callerState, enteredRustAfterLatch, duplicatePublish>>

TicketStates == {"Idle", "InFlight", "PublishedOk", "PublishedPanic", "Collected"}
CallerStates == {"Idle", "Parked", "ReturnedPoisoned", "ReturnedClosed"}

Init ==
    /\ goPoisoned = FALSE
    /\ rustPoisoned = FALSE
    /\ closed = FALSE
    /\ stopSignaled = FALSE
    /\ permitsHeld = 0
    /\ ticketState = [t \in Tickets |-> "Idle"]
    /\ publishCount = [t \in Tickets |-> 0]
    /\ callerState = [c \in Callers |-> "Idle"]
    /\ enteredRustAfterLatch = FALSE
    /\ duplicatePublish = FALSE

(* allocBuffer enters Rust only when Go has not latched closed/poisoned;
   ErrPanic or ErrPoisoned from Rust latches goPoisoned and signals stopCh. *)
AllocBufferFault ==
    /\ ~closed
    /\ (FAULT_SKIP_POISON_GUARD \/ ~goPoisoned)
    /\ enteredRustAfterLatch' = (enteredRustAfterLatch \/ goPoisoned)
    /\ rustPoisoned' = TRUE
    /\ goPoisoned' = TRUE
    /\ stopSignaled' = TRUE
    /\ UNCHANGED <<closed, permitsHeld, ticketState, publishCount, callerState,
                   duplicatePublish>>

(* submitInput acquires a permit and enters Rust when open and not latched. *)
SubmitTicket(t) ==
    /\ ~closed
    /\ (FAULT_SKIP_POISON_GUARD \/ ~goPoisoned)
    /\ ticketState[t] = "Idle"
    /\ permitsHeld < Cardinality(Tickets)
    /\ enteredRustAfterLatch' = (enteredRustAfterLatch \/ goPoisoned)
    /\ IF rustPoisoned
       THEN /\ goPoisoned' = TRUE
            /\ stopSignaled' = TRUE
            /\ UNCHANGED <<rustPoisoned, closed, permitsHeld, ticketState, publishCount,
                           callerState, duplicatePublish>>
       ELSE /\ permitsHeld' = permitsHeld + 1
            /\ ticketState' = [ticketState EXCEPT ![t] = "InFlight"]
            /\ UNCHANGED <<goPoisoned, rustPoisoned, closed, stopSignaled, publishCount,
                           callerState, duplicatePublish>>

(* A submitter parks waiting for a permit or uncollected slot. *)
CallerPark(c) ==
    /\ ~closed
    /\ ~goPoisoned
    /\ callerState[c] = "Idle"
    /\ callerState' = [callerState EXCEPT ![c] = "Parked"]
    /\ UNCHANGED <<goPoisoned, rustPoisoned, closed, stopSignaled, permitsHeld,
                   ticketState, publishCount, enteredRustAfterLatch, duplicatePublish>>

(* stopCh wakes parked callers immediately on poison or close. *)
CallerWakeOnStop(c) ==
    /\ callerState[c] = "Parked"
    /\ stopSignaled
    /\ callerState' = [callerState EXCEPT ![c] =
                        IF closed THEN "ReturnedClosed" ELSE "ReturnedPoisoned"]
    /\ UNCHANGED <<goPoisoned, rustPoisoned, closed, stopSignaled, permitsHeld,
                   ticketState, publishCount, enteredRustAfterLatch, duplicatePublish>>

(* Worker finishes normally and publishes completion once. *)
WorkerCompleteOk(t) ==
    /\ ticketState[t] = "InFlight"
    /\ ticketState' = [ticketState EXCEPT ![t] = "PublishedOk"]
    /\ publishCount' = [publishCount EXCEPT ![t] = @ + 1]
    /\ duplicatePublish' = (duplicatePublish \/ publishCount[t] >= 1)
    /\ UNCHANGED <<goPoisoned, rustPoisoned, closed, stopSignaled, permitsHeld,
                   callerState, enteredRustAfterLatch>>

(* Worker panics in engine, complete_tracked, or pre-complete deliver:
   poisons Rust handle and publishes exactly one fallback panic completion.
   When FAULT_DUPLICATE_PUBLISH is enabled, models a broken fallback that
   also publishes after WorkerCompleteOk already published the ticket. *)
WorkerPanicFallback(t) ==
    /\ (ticketState[t] = "InFlight" \/ (FAULT_DUPLICATE_PUBLISH /\ ticketState[t] = "PublishedOk" /\ publishCount[t] < 2))
    /\ rustPoisoned' = TRUE
    /\ ticketState' = [ticketState EXCEPT ![t] = "PublishedPanic"]
    /\ publishCount' = [publishCount EXCEPT ![t] = @ + 1]
    /\ duplicatePublish' = (duplicatePublish \/ publishCount[t] >= 1)
    /\ UNCHANGED <<goPoisoned, closed, stopSignaled, permitsHeld,
                   callerState, enteredRustAfterLatch>>

(* drainPipe collects completion, releases permit, and latches poison on panic. *)
DrainCollect(t) ==
    /\ ticketState[t] \in {"PublishedOk", "PublishedPanic"}
    /\ ticketState' = [ticketState EXCEPT ![t] = "Collected"]
    /\ permitsHeld' = permitsHeld - 1
    /\ IF ticketState[t] = "PublishedPanic"
       THEN /\ goPoisoned' = TRUE
            /\ stopSignaled' = TRUE
       ELSE UNCHANGED <<goPoisoned, stopSignaled>>
    /\ UNCHANGED <<rustPoisoned, closed, publishCount, callerState,
                   enteredRustAfterLatch, duplicatePublish>>

(* Handle.Close sets closed and signals stopCh immediately before joining workers. *)
CloseHandle ==
    /\ ~closed
    /\ closed' = TRUE
    /\ stopSignaled' = TRUE
    /\ UNCHANGED <<goPoisoned, rustPoisoned, permitsHeld, ticketState, publishCount,
                   callerState, enteredRustAfterLatch, duplicatePublish>>

Next ==
    \/ AllocBufferFault
    \/ CloseHandle
    \/ \E t \in Tickets :
        \/ SubmitTicket(t)
        \/ WorkerCompleteOk(t)
        \/ WorkerPanicFallback(t)
        \/ DrainCollect(t)
    \/ \E c \in Callers :
        \/ CallerPark(c)
        \/ CallerWakeOnStop(c)

Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

(* --- Safety Invariants --- *)

TypeOK ==
    /\ goPoisoned \in BOOLEAN
    /\ rustPoisoned \in BOOLEAN
    /\ closed \in BOOLEAN
    /\ stopSignaled \in BOOLEAN
    /\ permitsHeld \in 0..Cardinality(Tickets)
    /\ ticketState \in [Tickets -> TicketStates]
    /\ publishCount \in [Tickets -> 0..2]
    /\ callerState \in [Callers -> CallerStates]
    /\ enteredRustAfterLatch \in BOOLEAN
    /\ duplicatePublish \in BOOLEAN

NoWorkAfterPoisonLatch == ~enteredRustAfterLatch

NoDuplicatePublish == (~duplicatePublish) /\ (\A t \in Tickets : publishCount[t] <= 1)

ActiveTickets == {t \in Tickets : ticketState[t] \in {"InFlight", "PublishedOk", "PublishedPanic"}}

PermitsMatchActiveTickets == permitsHeld = Cardinality(ActiveTickets)

PoisonSignalsStop == (goPoisoned \/ closed) => stopSignaled

(* --- Liveness Properties --- *)

EveryInFlightTicketEventuallyCompletes ==
    \A t \in Tickets : (ticketState[t] = "InFlight") ~> (ticketState[t] = "Collected")

StopEventuallyWakesAllParkedCallers ==
    stopSignaled ~> (\A c \in Callers : callerState[c] # "Parked")

=============================================================================
