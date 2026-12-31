--------------------------- MODULE RingWakeTokens ---------------------------
(*
 * Formal model of Gusset's completion-ring wake-token handshake between
 * Handle::complete_tracked (completion.rs), Ring::{take_waiter, note_failed_wake}
 * (ring.rs), and ticketReader::{next, waitRing, reconcileFailedWakes}
 * (ticket_reader.go).
 *
 * RingShared.waiting is modeled as:
 *   - waitingBit (bit 0): 1 while reader is announcing/parked, 0 otherwise
 *   - failedWakes (bits 1..31): count of failed wake-token pipe writes
 *
 * Invariants verified:
 *   - NoLostWake (Dekker property): if the reader is parked while a ring
 *     completion is ready, a wake token is in the pipe, a worker wake write
 *     is in flight, or the pipe is broken.
 *   - TokensOwedNonNegative: tokensOwed never goes negative.
 *
 * Liveness verified:
 *   - TokensOwedEventuallyBalanced: once all jobs and wake writes settle,
 *     tokensOwed returns to 0 (no permanent drift or readNow spin).
 *)

EXTENDS Integers

CONSTANTS CAPACITY, MAX_JOBS, FAULT_SKIP_TOKENS_OWED_INC

VARIABLES
    jobsRemaining,
    ringCount,
    waitingBit,
    failedWakes,
    inFlightWakes,
    pipeTokens,
    pipeOverflows,
    bufTokens,
    bufOverflows,
    overflowCount,
    overflowSeen,
    tokensOwed,
    pipeBroken,
    readerState

vars == <<jobsRemaining, ringCount, waitingBit, failedWakes, inFlightWakes,
          pipeTokens, pipeOverflows, bufTokens, bufOverflows,
          overflowCount, overflowSeen, tokensOwed, pipeBroken, readerState>>

ReaderStates == {"Loop", "Announced", "Parked", "AfterPark", "Exited"}

MaxTokens == MAX_JOBS + 2

Init ==
    /\ jobsRemaining = MAX_JOBS
    /\ ringCount = 0
    /\ waitingBit = 0
    /\ failedWakes = 0
    /\ inFlightWakes = 0
    /\ pipeTokens = 0
    /\ pipeOverflows = 0
    /\ bufTokens = 0
    /\ bufOverflows = 0
    /\ overflowCount = 0
    /\ overflowSeen = 0
    /\ tokensOwed = 0
    /\ pipeBroken = FALSE
    /\ readerState = "Loop"

(* Worker publishes a completion into the ring and checks Ring::take_waiter().
   When the ring is full, spills the completion into the pipe and increments
   RingShared.overflow (completion.rs:L173-L189). *)
WorkerPublish ==
    /\ jobsRemaining > 0
    /\ jobsRemaining' = jobsRemaining - 1
    /\ IF ringCount < CAPACITY
       THEN /\ ringCount' = ringCount + 1
            /\ IF waitingBit = 1
               THEN /\ waitingBit' = 0
                    /\ inFlightWakes' = inFlightWakes + 1
               ELSE UNCHANGED <<waitingBit, inFlightWakes>>
            /\ UNCHANGED <<pipeOverflows, overflowCount>>
       ELSE /\ IF ~pipeBroken
               THEN /\ pipeOverflows' = pipeOverflows + 1
                    /\ overflowCount' = overflowCount + 1
               ELSE UNCHANGED <<pipeOverflows, overflowCount>>
            /\ UNCHANGED <<ringCount, waitingBit, inFlightWakes>>
    /\ UNCHANGED <<failedWakes, pipeTokens, bufTokens, bufOverflows,
                   overflowSeen, tokensOwed, pipeBroken, readerState>>

(* Worker's publish_completion(0) succeeds: wake token lands in the pipe. *)
WorkerWakeSucceed ==
    /\ inFlightWakes > 0
    /\ ~pipeBroken
    /\ inFlightWakes' = inFlightWakes - 1
    /\ pipeTokens' = pipeTokens + 1
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   pipeOverflows, bufTokens, bufOverflows, overflowCount,
                   overflowSeen, tokensOwed, pipeBroken, readerState>>

(* Worker's publish_completion(0) fails (closed/EPIPE): calls Ring::note_failed_wake(). *)
WorkerWakeFail ==
    /\ inFlightWakes > 0
    /\ inFlightWakes' = inFlightWakes - 1
    /\ failedWakes' = failedWakes + 1
    /\ pipeBroken' = TRUE
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, pipeTokens,
                   pipeOverflows, bufTokens, bufOverflows, overflowCount,
                   overflowSeen, tokensOwed, readerState>>

(* Pipe closes externally while idle or active. *)
BreakPipe ==
    /\ ~pipeBroken
    /\ pipeBroken' = TRUE
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, pipeOverflows, bufTokens,
                   bufOverflows, overflowCount, overflowSeen, tokensOwed, readerState>>

(* Reader pops a ready ring slot in next(). *)
ReaderPopRing ==
    /\ readerState = "Loop"
    /\ ringCount > 0
    /\ ringCount' = ringCount - 1
    /\ UNCHANGED <<jobsRemaining, waitingBit, failedWakes, inFlightWakes,
                   pipeTokens, pipeOverflows, bufTokens, bufOverflows,
                   overflowCount, overflowSeen, tokensOwed, pipeBroken, readerState>>

(* Reader parses a buffered wake token (ticket 0) in next(). *)
ReaderParseBufferedToken ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens > 0
    /\ bufTokens' = bufTokens - 1
    /\ tokensOwed' = tokensOwed - 1
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, pipeOverflows, bufOverflows,
                   overflowCount, overflowSeen, pipeBroken, readerState>>

(* Reader parses a buffered overflow completion record in next(). *)
ReaderParseBufferedOverflow ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufOverflows > 0
    /\ bufOverflows' = bufOverflows - 1
    /\ overflowSeen' = overflowSeen + 1
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, pipeOverflows, bufTokens,
                   overflowCount, tokensOwed, pipeBroken, readerState>>

(* Reader reconciles failed wake writes from bits 1..31 in next(). *)
ReaderReconcileFailedWakes ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ bufOverflows = 0
    /\ tokensOwed > 0
    /\ failedWakes > 0
    /\ tokensOwed' = tokensOwed - failedWakes
    /\ failedWakes' = 0
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, inFlightWakes,
                   pipeTokens, pipeOverflows, bufTokens, bufOverflows,
                   overflowCount, overflowSeen, pipeBroken, readerState>>

(* Reader performs non-blocking fillMode(readNow) for a wake token when
   tokensOwed > 0 or overflowPending. *)
ReaderReadNowToken ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ bufOverflows = 0
    /\ (tokensOwed > 0 \/ overflowCount > overflowSeen)
    /\ failedWakes = 0
    /\ pipeTokens > 0
    /\ pipeTokens' = pipeTokens - 1
    /\ bufTokens' = bufTokens + 1
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeOverflows, bufOverflows, overflowCount,
                   overflowSeen, tokensOwed, pipeBroken, readerState>>

(* Reader performs non-blocking fillMode(readNow) for an overflow record. *)
ReaderReadNowOverflow ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ bufOverflows = 0
    /\ (tokensOwed > 0 \/ overflowCount > overflowSeen)
    /\ failedWakes = 0
    /\ pipeOverflows > 0
    /\ pipeOverflows' = pipeOverflows - 1
    /\ bufOverflows' = bufOverflows + 1
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, bufTokens, overflowCount,
                   overflowSeen, tokensOwed, pipeBroken, readerState>>

(* fillMode(readNow) sees EOF/error on a broken empty pipe and resets non-negative tokensOwed. *)
ReaderReadNowError ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ bufOverflows = 0
    /\ (tokensOwed > 0 \/ overflowCount > overflowSeen)
    /\ failedWakes = 0
    /\ pipeTokens = 0
    /\ pipeOverflows = 0
    /\ pipeBroken
    /\ tokensOwed' = IF tokensOwed >= 0 THEN 0 ELSE tokensOwed
    /\ readerState' = "Exited"
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, pipeOverflows, bufTokens,
                   bufOverflows, overflowCount, overflowSeen, pipeBroken>>

(* Reader enters waitRing(): atomic.OrUint32(waiting, 1). *)
ReaderAnnounceWait ==
    /\ readerState = "Loop"
    /\ ringCount = 0
    /\ bufTokens = 0
    /\ bufOverflows = 0
    /\ ((tokensOwed = 0 /\ overflowCount = overflowSeen)
        \/ (pipeTokens = 0 /\ pipeOverflows = 0 /\ failedWakes = 0 /\ ~pipeBroken))
    /\ waitingBit' = 1
    /\ readerState' = "Announced"
    /\ UNCHANGED <<jobsRemaining, ringCount, failedWakes, inFlightWakes,
                   pipeTokens, pipeOverflows, bufTokens, bufOverflows,
                   overflowCount, overflowSeen, tokensOwed, pipeBroken>>

(* Reader re-checks ringReady() and overflowPending() before parking in fillMode(readPark). *)
ReaderCheckRingBeforePark ==
    /\ readerState = "Announced"
    /\ IF ringCount > 0 \/ overflowCount > overflowSeen
       THEN readerState' = "AfterPark"
       ELSE readerState' = "Parked"
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, pipeOverflows, bufTokens,
                   bufOverflows, overflowCount, overflowSeen, tokensOwed, pipeBroken>>

(* Parked reader wakes from fillMode(readPark) on a wake token in the pipe. *)
ReaderWakeFromParkToken ==
    /\ readerState = "Parked"
    /\ pipeTokens > 0
    /\ pipeTokens' = pipeTokens - 1
    /\ bufTokens' = bufTokens + 1
    /\ readerState' = "AfterPark"
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeOverflows, bufOverflows, overflowCount,
                   overflowSeen, tokensOwed, pipeBroken>>

(* Parked reader wakes from fillMode(readPark) on an overflow completion in the pipe. *)
ReaderWakeFromParkOverflow ==
    /\ readerState = "Parked"
    /\ pipeOverflows > 0
    /\ pipeOverflows' = pipeOverflows - 1
    /\ bufOverflows' = bufOverflows + 1
    /\ readerState' = "AfterPark"
    /\ UNCHANGED <<jobsRemaining, ringCount, waitingBit, failedWakes,
                   inFlightWakes, pipeTokens, bufTokens, overflowCount,
                   overflowSeen, tokensOwed, pipeBroken>>

(* Parked reader wakes from fillMode(readPark) with EOF/error: clears waiting and non-negative tokensOwed. *)
ReaderWakeFromParkError ==
    /\ readerState = "Parked"
    /\ pipeTokens = 0
    /\ pipeOverflows = 0
    /\ pipeBroken
    /\ waitingBit' = 0
    /\ failedWakes' = 0
    /\ tokensOwed' = IF tokensOwed >= 0 THEN 0 ELSE tokensOwed
    /\ readerState' = "Exited"
    /\ UNCHANGED <<jobsRemaining, ringCount, inFlightWakes,
                   pipeTokens, pipeOverflows, bufTokens, bufOverflows,
                   overflowCount, overflowSeen, pipeBroken>>

(* Reader finishes waitRing(): atomic.SwapUint32(waiting, 0) and reconciles tokensOwed. *)
ReaderFinishWaitRing ==
    /\ readerState = "AfterPark"
    /\ LET added == IF (~FAULT_SKIP_TOKENS_OWED_INC /\ waitingBit = 0) THEN 1 ELSE 0
           nextOwed == tokensOwed + added
       IN tokensOwed' = nextOwed - failedWakes
    /\ waitingBit' = 0
    /\ failedWakes' = 0
    /\ readerState' = "Loop"
    /\ UNCHANGED <<jobsRemaining, ringCount, inFlightWakes,
                   pipeTokens, pipeOverflows, bufTokens, bufOverflows,
                   overflowCount, overflowSeen, pipeBroken>>

Next ==
    \/ WorkerPublish
    \/ WorkerWakeSucceed
    \/ WorkerWakeFail
    \/ BreakPipe
    \/ ReaderPopRing
    \/ ReaderParseBufferedToken
    \/ ReaderParseBufferedOverflow
    \/ ReaderReconcileFailedWakes
    \/ ReaderReadNowToken
    \/ ReaderReadNowOverflow
    \/ ReaderReadNowError
    \/ ReaderAnnounceWait
    \/ ReaderCheckRingBeforePark
    \/ ReaderWakeFromParkToken
    \/ ReaderWakeFromParkOverflow
    \/ ReaderWakeFromParkError
    \/ ReaderFinishWaitRing

Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

(* --- Safety Invariants --- *)

TypeOK ==
    /\ jobsRemaining \in 0..MAX_JOBS
    /\ ringCount \in 0..CAPACITY
    /\ waitingBit \in 0..1
    /\ failedWakes \in 0..MaxTokens
    /\ inFlightWakes \in 0..MaxTokens
    /\ pipeTokens \in 0..MaxTokens
    /\ pipeOverflows \in 0..MAX_JOBS
    /\ bufTokens \in 0..MaxTokens
    /\ bufOverflows \in 0..MAX_JOBS
    /\ overflowCount \in 0..MAX_JOBS
    /\ overflowSeen \in 0..MAX_JOBS
    /\ tokensOwed \in (-MaxTokens)..MaxTokens
    /\ pipeBroken \in BOOLEAN
    /\ readerState \in ReaderStates

NoLostWake ==
    (readerState = "Parked" /\ (ringCount > 0 \/ overflowCount > overflowSeen)) =>
        (pipeTokens > 0 \/ pipeOverflows > 0 \/ inFlightWakes > 0 \/ pipeBroken)

TokensOwedNonNegative == tokensOwed >= 0

(* --- Liveness Properties --- *)

TokensOwedEventuallyBalanced ==
    (jobsRemaining = 0 /\ ringCount = 0 /\ inFlightWakes = 0) ~> (tokensOwed = 0)

=============================================================================
