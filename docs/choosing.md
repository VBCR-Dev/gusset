# Should you adopt Gusset?

[Documentation Hub](README.md) · [Why Gusset is Needed](why.md) · [Adoption Guide](adoption.md) · [Benchmarks, Plotted](benchmarks.md)

Short answer: **only if your Rust calls are slow enough and concurrent enough**,
and only as a pinned dependency you are willing to read. This page gives you the
two numbers that decide it, what each adoption tier actually has to do
differently, and where Gusset is the wrong tool.

Every figure here is drawn from committed benchmark output by
[`tools/benchplot`](../tools/benchplot), the same way the README's table is drawn
by `tools/benchdoc`. `make docs-check` fails if a chart, table, spread, or
provenance caption drifts from its data. Each generated table below states its
own host, platform, Go version, Rust version, and recording date: the
darwin/arm64 transport crossover was recorded on Go 1.27.2 / Rust 1.99.0, the
darwin/arm64 concurrency sweep on Go 1.27.1 / Rust 1.98.0, and the
Linux x86-64 crossover, concurrency and spin-policy datasets on Go 1.27.5 / Rust 1.100.1.
The Linux SIMD copy-in dataset is older, on Go 1.27.0 / Rust 1.100.1.
[Benchmarks, plotted](benchmarks.md) charts the rest of the committed results.
Re-run `make bench-crossover && make bench-scaling` on yours; the shapes should
hold, the constants will not.

---

## Gusset does not save overhead. It caps it.

This is the thing to be clear about before anything else. **On one call, Gusset
cannot beat raw cgo, by construction.** It does everything the cgo call does and
then a semaphore, a submit, a worker hop, a pipe write and a netpoller wake on
top — a few microseconds a blocking `C.rs_do_work()` does not pay.

(At high concurrency, blocking cgo still wins on wall clock: on the committed
darwin/arm64 scaling sweep, raw cgo beats Gusset on all 6/6 samples at 2048
in-flight calls by 10.03% — 874.50 ms vs 962.21 ms median — with 3.23× tighter
spread (22.19 ms vs 71.64 ms), and wins 6/6 at 512 concurrency by 6.29%. Gusset
is not faster at high concurrency; it trades that wall-clock overhead for
bounded OS threads and cancellable callers.)

What it changes is the *shape* of the cost. A blocking cgo call is cheap per
call and unbounded in aggregate: each in-flight call parks an OS thread, so your
thread count tracks your request concurrency. Gusset is a few microseconds per
call and flat in aggregate: concurrency queues on a Go channel and the thread
count tracks the pool you configured.

So the question is never "is Gusset faster". It is **"is my per-call overhead
small enough relative to my work, and is my concurrency high enough to care
about the threads".**

---

## The two numbers that decide it

### 1. How long does one call into Rust take?

![Gusset's cost as a ratio of blocking cgo, against work per call](img/crossover.svg)

![Gusset's cost as a ratio of blocking cgo on Linux x86-64, against work per call](img/crossover-linux-amd64.svg)

Both transports run a byte-identical Rust loop (`rs_spin` in
`bench/seed/rs`, and diagnostic mode 11 in `gusset::pool`), so the gap between
them is transport and nothing else.

The curve is the whole argument. At a noop the ratio is orders of magnitude
(the table under "The measured numbers" has the figures), and that is the
honest worst case — it is also a workload nobody has.
By the time a call does a few hundred microseconds of real work the coordination
has disappeared into the noise.

| work per call | what Gusset costs you |
| --- | --- |
| under ~1 µs | **don't**. The overhead is the workload. Write it in Go, or call it with raw cgo. |
| ~1–10 µs | serial, a multiple of raw cgo at the low end, closing toward it by 10 µs; under parallel load still several times raw cgo, because the coordination caps throughput. Write it in Go or raw cgo unless the thread bound is the point |
| ~70 µs | noticeable — single-digit percent serial, more under load |
| ~700 µs | a few percent |
| milliseconds and up | unmeasurable against the work |

If you are embedding Rust for a tokenizer, a regex scan, a proof verifier, an
image or audio transform, a search-index probe or a large parse, you are almost
certainly in the "few percent" band. If you are embedding it to add two numbers,
you are in the "don't" band and no amount of tuning fixes that.

**Where raw cgo wins, and where Go does.** On a single call raw cgo wins by
construction (see the top of this page); what the measurement adds is by how
much, and from what size it stops mattering. The crossover table under "The
measured numbers" gives, for a serial caller and for the parallel load its rows
name, the work size from which Gusset comes within each of the table's ratio
limits of raw cgo, and lists any arm in which Gusset comes out ahead. It is
generated from the committed recording, so read the limits, the goroutine count
and the answer there, not here. Under parallel load the lines sit at larger work
sizes than serial, because the coordination caps Gusset's throughput while
blocking cgo runs the calls side by side. The arms are the table's rows and
nothing is interpolated between them, so a workload between two rows is
somewhere between their answers.

The Linux x86-64 crossover table also includes three baselines alongside raw cgo
and Gusset (the darwin/arm64 recording predates them):
**PureGo** (the exact same `rs_spin` loop compiled as Go), **SemCgo** (raw cgo
behind a buffered-channel semaphore sized to `poolSize()`), and **IsolateIPC**
(the same spin loop sent over `internal/isolate`'s pipe-backed helper process).
PureGo measures the boundary directly rather than inferring it from the noop row:
below ~1 µs, plain Go beats every FFI transport because it crosses no boundary at
all; once the spin loop dominates (~10 µs and up), PureGo, raw cgo, and SemCgo
converge on the work itself. SemCgo shows what a five-line Go channel semaphore
buys: it bounds OS threads nearly as tightly as Gusset at a fraction of the
per-call overhead. If a thread cap is all you need, SemCgo is enough. Reach for
Gusset when you also need its panic firewall (catching Rust panics instead of
aborting the Go process), cooperative cancellation and deadline release (freeing
the caller goroutine without waiting for Rust to return), and dedicated worker
thread isolation; reach for out-of-process IsolateIPC only when native code can
`SIGSEGV` or `SIGABRT` and justifies hundreds of microseconds of IPC overhead per
call. Gusset sets no target ratio to raw cgo on small calls: it caps overhead
rather than removing it, and this page reports where the measured line falls
instead of claiming it clears a bar.

### 2. How many calls are in flight at once?

![Peak OS threads against concurrent in-flight calls](img/threads.svg)

![Peak OS threads against concurrent in-flight calls on Linux x86-64](img/threads-linux-amd64.svg)

This is the failure Gusset exists to prevent, and it only appears above
`GOMAXPROCS`. Below that the Go runtime already has the threads it needs and
blocking cgo looks free — which is exactly why a benchmark using
`testing.B.RunParallel` will tell you cgo is fine. It runs `GOMAXPROCS`
goroutines.

A server does not work that way. With hundreds of in-flight requests each
holding a thread inside Rust, Go's `sysmon` hands the P to a fresh M, that
goroutine enters cgo too, and the count climbs. Go's hard ceiling is 10,000
threads; past it the process dies with `runtime: program exceeds 10000-thread
limit`.

The effect is a function of *how long each call blocks*, not just how many there
are. `sysmon` only retakes a P after ~20 µs and wakes on a 20 µs–10 ms tick, so
short calls return before it looks. Millisecond-scale calls retake every time.
The chart above uses ~7 ms calls.

## The measured numbers

Everything in this section is generated from the committed recordings by
`tools/benchplot`, the same medians the charts above are drawn from. Do not edit
it by hand — `make docs-check` fails when it drifts from the data, which is
exactly how the previous, hand-typed version of this table came to quote thread
counts three recordings out of date.

<!-- BENCHPLOT:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->

**Cost per call, by how much work the call does (darwin/arm64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread. Both transports run a byte-identical Rust loop, so the difference is transport alone.

| work per call | cgo, serial | Gusset, serial | ratio | cgo, 18 goroutines | Gusset, 18 goroutines | ratio |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 16.27 ns ± 3% (15.80 ns–17.09 ns) | 1.34 µs ± 3% (1.30 µs–1.38 µs) | 82.2× | 1.52 ns ± 8% (1.40 ns–1.66 ns) | 2.66 µs ± 5% (2.50 µs–2.81 µs) | 1743× |
| 718 ns | 702.15 ns ± 1% (697.40 ns–710.10 ns) | 2.17 µs ± 28% (2.05 µs–20.02 µs) ⚠ 828.4% | 3.09× | 44.94 ns ± 6% (44.02 ns–53.35 ns) | 2.73 µs ± 7% (2.52 µs–2.86 µs) | 60.8× |
| 7 µs | 7.29 µs ± 6% (7.17 µs–7.88 µs) | 9.04 µs ± 3% (8.83 µs–9.54 µs) | 1.24× | 495.15 ns ± 9% (439.60 ns–549.50 ns) | 3.00 µs ± 3% (2.94 µs–3.16 µs) | 6.06× |
| 72 µs | 75.24 µs ± 6% (73.21 µs–80.34 µs) | 79.53 µs ± 6% (76.23 µs–151.14 µs) ⚠ 94.2% | 1.06× | 4.49 µs ± 4% (4.43 µs–4.72 µs) | 5.18 µs ± 5% (4.82 µs–5.39 µs) | 1.15× |
| 720 µs | 724.30 µs ± 3% (710.31 µs–753.78 µs) | 738.11 µs ± 1% (728.84 µs–742.69 µs) | 1.02× | 45.90 µs ± 5% (44.12 µs–49.37 µs) | 47.18 µs ± 4% (46.28 µs–49.10 µs) | 1.03× |

> **High-variance rows** (`⚠` marks `(max − min) / median ≥ 50%`):
> - `BenchmarkCrossoverSerial/Gusset/1000it-697ns`: median 2.17 µs, range 2.05 µs–20.02 µs (**828.4%** spread across 10 samples)
> - `BenchmarkCrossoverSerial/Gusset/100000it-71us`: median 79.53 µs, range 76.23 µs–151.14 µs (**94.2%** spread across 10 samples)

*Provenance: `transport-darwin-arm64-go1.27.2-rust1.99.0.txt` — host `Bharaths-MacBook-Pro.local` (Apple M5 Pro, darwin/arm64), Go 1.27.2, Rust 1.99.0, recorded 2026-10-10.*

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover; when an arm's 95% confidence interval upper bound (Gusset high ÷ raw cgo low) still crosses the limit, the cell says so.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 7 µs (1.24×); not at 718 ns (3.09×) | from 72 µs (1.06×; 95% CI up to 1.15× crosses 1.1×); not at 7 µs (1.24×) | none of the 5 arms |
| 18 goroutines | from 72 µs (1.15×); not at 7 µs (6.06×) | from 720 µs (1.03×; 95% CI up to 1.11× crosses 1.1×); not at 72 µs (1.15×) | none of the 5 arms |

The arms recorded are noop, 718 ns, 7 µs, 72 µs and 720 µs, 10 repetitions each. A crossover is bracketed by those arms, not interpolated between them.

**Cost of concurrency (darwin/arm64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread over the committed sweep, each transport in its own process.

| in-flight calls | peak threads, cgo | peak threads, Gusset | peak RSS, cgo | peak RSS, Gusset | wall clock, cgo | wall clock, Gusset |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 28 ± 44% (26–41) ⚠ 52.6% | 11 ± 0% (11–11) | 11.4 MiB ± 12% (10.0–12.6) | 10.7 MiB ± 6% (10.1–11.4) | 15.6 ms ± 22% (14.7 ms–19.0 ms) | 15.4 ms ± 12% (14.7 ms–17.3 ms) |
| 128 | 90 ± 26% (67–90) | 15 ± 13% (13–15) | 16.9 MiB ± 16% (14.3–17.6) | 13.7 MiB ± 10% (12.3–14.3) | 58.1 ms ± 13% (55.7 ms–65.6 ms) | 59.2 ms ± 12% (58.9 ms–66.3 ms) |
| 512 | 178 ± 0% (178–178) | 21 ± 0% (21–21) | 24.3 MiB ± 6% (22.9–24.8) | 18.3 MiB ± 8% (16.9–18.8) | 220.3 ms ± 2% (216.2 ms–223.2 ms) | 234.1 ms ± 2% (229.2 ms–239.7 ms) |
| 2048 | 255 ± 0% (255–255) | 21 ± 0% (21–21) | 33.4 MiB ± 6% (31.2–34.6) | 24.4 MiB ± 3% (23.6–24.6) | 874.5 ms ± 2% (869.0 ms–891.2 ms) | 962.2 ms ± 5% (910.7 ms–982.3 ms) |

*Provenance: `scaling-rawcgo-darwin-arm64-go1.27.1-rust1.98.0.txt` + `scaling-gusset-darwin-arm64-go1.27.1-rust1.98.0.txt` — host `Mac.lan` (Apple M5 Pro, darwin/arm64), Go 1.27.1, Rust 1.98.0, recorded 2026-09-21.*

Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **14.2 GiB** for blocking cgo and **643 MiB** for Gusset, over 226.5 and 10 extra OS threads — **64 MiB and 64 MiB per thread** respectively.

**Cost per call, by how much work the call does (linux/amd64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread. Every transport runs the identical `rs_spin` integer loop, so the difference is transport alone.

| work per call | PureGo, serial | RawCgo, serial | SemCgo, serial | Gusset, serial | IsolateIPC, serial | Gusset/RawCgo | PureGo, 4 goroutines | RawCgo, 4 goroutines | SemCgo, 4 goroutines | Gusset, 4 goroutines | IsolateIPC, 4 goroutines | Gusset/RawCgo |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 1.21 ns ± 0% (1.21 ns–1.22 ns) | 37.91 ns ± 1% (37.77 ns–38.28 ns) | 85.97 ns ± 0% (85.67 ns–86.28 ns) | 2.62 µs ± 2% (2.56 µs–2.67 µs) | 148.63 µs ± 5% (139.85 µs–154.65 µs) | 69.2× | 0.61 ns ± 1% (0.60 ns–0.61 ns) | 10.59 ns ± 3% (10.38 ns–11.29 ns) | 130.55 ns ± 3% (125.40 ns–133.80 ns) | 2.03 µs ± 1% (2.00 µs–2.06 µs) | 46.83 µs ± 15% (45.56 µs–53.94 µs) | 192× |
| 1.1 µs | 1.00 µs ± 0% (1.00 µs–1.01 µs) | 1.08 µs ± 0% (1.08 µs–1.09 µs) | 1.12 µs ± 0% (1.12 µs–1.12 µs) | 3.67 µs ± 3% (3.54 µs–3.79 µs) | 137.95 µs ± 27% (134.04 µs–175.75 µs) | 3.40× | 250.75 ns ± 0% (250.40 ns–251.30 ns) | 322.10 ns ± 1% (318.40 ns–326.10 ns) | 368.20 ns ± 2% (361.70 ns–374.90 ns) | 1.93 µs ± 2% (1.87 µs–1.96 µs) | 53.42 µs ± 9% (49.61 µs–59.69 µs) | 5.98× |
| 1.5 µs | 1.46 µs ± 0% (1.46 µs–1.48 µs) | 1.56 µs ± 1% (1.55 µs–1.59 µs) | 1.59 µs ± 0% (1.59 µs–1.59 µs) | 4.20 µs ± 2% (4.09 µs–4.28 µs) | 175.92 µs ± 8% (156.91 µs–183.63 µs) | 2.70× | 364.75 ns ± 0% (364.10 ns–365.90 ns) | 473.65 ns ± 2% (468.10 ns–493.30 ns) | 505.70 ns ± 1% (497.60 ns–513.30 ns) | 2.03 µs ± 2% (2.01 µs–2.08 µs) | 51.74 µs ± 7% (50.24 µs–57.29 µs) | 4.29× |
| 10 µs | 10.29 µs ± 3% (10.10 µs–10.58 µs) | 11.59 µs ± 9% (10.57 µs–13.17 µs) | 10.61 µs ± 0% (10.60 µs–10.62 µs) | 13.51 µs ± 1% (13.37 µs–13.81 µs) | 173.59 µs ± 4% (166.27 µs–186.25 µs) | 1.17× | 2.53 µs ± 0% (2.53 µs–2.54 µs) | 3.25 µs ± 1% (3.19 µs–3.42 µs) | 3.29 µs ± 2% (3.25 µs–3.35 µs) | 4.35 µs ± 2% (4.22 µs–4.55 µs) | 54.37 µs ± 4% (53.10 µs–57.47 µs) | 1.34× |
| 15 µs | 14.66 µs ± 0% (14.63 µs–14.68 µs) | 15.87 µs ± 8% (15.34 µs–17.81 µs) | 15.50 µs ± 1% (15.38 µs–15.99 µs) | 18.52 µs ± 3% (18.29 µs–20.07 µs) | 159.57 µs ± 6% (154.54 µs–170.04 µs) | 1.17× | 3.67 µs ± 0% (3.66 µs–3.67 µs) | 4.77 µs ± 3% (4.72 µs–4.98 µs) | 4.75 µs ± 3% (4.65 µs–4.92 µs) | 6.08 µs ± 4% (5.96 µs–6.50 µs) | 55.32 µs ± 3% (53.27 µs–57.84 µs) | 1.27× |
| 104 µs | 101.03 µs ± 0% (100.88 µs–101.88 µs) | 113.22 µs ± 1% (112.51 µs–118.15 µs) | 112.15 µs ± 1% (111.41 µs–113.27 µs) | 124.26 µs ± 0% (123.60 µs–126.01 µs) | 300.25 µs ± 10% (264.20 µs–324.04 µs) | 1.097× | 25.31 µs ± 2% (25.26 µs–26.64 µs) | 29.42 µs ± 2% (28.96 µs–30.04 µs) | 30.10 µs ± 2% (29.53 µs–30.91 µs) | 43.32 µs ± 0% (43.02 µs–44.74 µs) | 98.99 µs ± 7% (92.17 µs–106.83 µs) | 1.47× |
| 1.0 ms | 1.0 ms ± 1% (1.0 ms–1.1 ms) | 1.1 ms ± 1% (1.1 ms–1.1 ms) | 1.1 ms ± 0% (1.1 ms–1.1 ms) | 1.1 ms ± 1% (1.1 ms–1.2 ms) | 1.5 ms ± 4% (1.4 ms–1.5 ms) | 1.08× | 252.99 µs ± 0% (252.53 µs–289.60 µs) | 269.86 µs ± 1% (268.49 µs–273.44 µs) | 273.21 µs ± 1% (270.37 µs–276.90 µs) | 297.62 µs ± 0% (295.68 µs–299.35 µs) | 423.63 µs ± 6% (398.13 µs–484.32 µs) | 1.103× |

*Provenance: `transport-linux-amd64-go1.27.5-rust1.100.1.txt` + `isolate-linux-amd64-go1.27.5-rust1.100.1.txt` — host `vm` (Intel(R) Xeon(R) Processor @ 2.60GHz, linux/amd64), Go 1.27.5, Rust 1.100.1, recorded 2026-12-30.*

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover; when an arm's 95% confidence interval upper bound (Gusset high ÷ raw cgo low) still crosses the limit, the cell says so.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 10 µs (1.17×); not at 1.5 µs (2.70×) | from 104 µs (1.097×; 95% CI up to 1.11× crosses 1.1×); not at 15 µs (1.17×) | none of the 7 arms |
| 4 goroutines | from 10 µs (1.34×); not at 1.5 µs (4.29×) | no arm; the largest, 1.0 ms, is 1.103× | none of the 7 arms |

The arms recorded are noop, 1.1 µs, 1.5 µs, 10 µs, 15 µs, 104 µs and 1.0 ms, 10 repetitions each. A crossover is bracketed by those arms, not interpolated between them.

**Cost of concurrency (linux/amd64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread over the committed sweep, each transport in its own process.

| in-flight calls | peak threads, cgo | peak threads, SemCgo | peak threads, Gusset | peak RSS, cgo | peak RSS, SemCgo | peak RSS, Gusset | wall clock, cgo | wall clock, SemCgo | wall clock, Gusset |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 30 ± 10% (29–33) | 11 ± 0% (11–11) | 7 ± 14% (7–8) | 10.0 MiB ± 2% (10.0–10.3) | 9.8 MiB ± 2% (9.7–9.9) | 10.4 MiB ± 2% (10.3–10.6) | 98.7 ms ± 8% (93.0 ms–106.9 ms) | 97.8 ms ± 3% (96.4 ms–101.2 ms) | 96.1 ms ± 2% (94.2 ms–98.0 ms) |
| 128 | 44 ± 16% (37–51) | 11 ± 0% (11–11) | 8 ± 7% (7–8) | 11.3 MiB ± 4% (11.0–11.8) | 11.7 MiB ± 1% (11.6–11.8) | 12.6 MiB ± 1% (12.4–12.7) | 356.9 ms ± 8% (351.9 ms–384.8 ms) | 377.1 ms ± 3% (375.4 ms–387.4 ms) | 366.6 ms ± 1% (363.5 ms–370.0 ms) |
| 512 | 44 ± 15% (40–51) | 12 ± 8% (12–13) | 8 ± 12% (8–9) | 12.8 MiB ± 2% (12.6–13.0) | 14.2 MiB ± 2% (14.1–14.4) | 15.6 MiB ± 1% (15.6–15.8) | 1.39 s ± 7% (1.38 s–1.48 s) | 1.50 s ± 1% (1.48 s–1.51 s) | 1.45 s ± 4% (1.45 s–1.50 s) |
| 2048 | 48 ± 13% (42–51) | 12 ± 4% (12–13) | 8 ± 12% (8–9) | 16.7 MiB ± 1% (16.5–16.8) | 17.4 MiB ± 1% (17.3–17.5) | 23.1 MiB ± 2% (22.7–23.3) | 5.66 s ± 12% (5.49 s–6.36 s) | 5.97 s ± 1% (5.94 s–6.02 s) | 5.81 s ± 1% (5.77 s–5.84 s) |

*Provenance: `scaling-rawcgo-linux-amd64-go1.27.5-rust1.100.1.txt` + `scaling-semcgo-linux-amd64-go1.27.5-rust1.100.1.txt` + `scaling-gusset-linux-amd64-go1.27.5-rust1.100.1.txt` — host `vm` (Intel(R) Xeon(R) Processor @ 2.60GHz, linux/amd64), Go 1.27.5, Rust 1.100.1, recorded 2026-12-30.*

Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **288 MiB** for blocking cgo, **108 MiB** for SemCgo, and **72 MiB** for Gusset, over 18.5, 1.5, and 1 extra OS threads respectively — **16 MiB per thread** for blocking cgo. SemCgo and Gusset added too few threads to divide by.

**Spin policy comparison (`SpinBalanced` vs `SpinLowCPU`).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread from the committed spin-policy recording (`make bench-spin-policy`), showing wall-clock `ns/op` and process CPU time `cpu-ns/op` (`CPU / wall` in parentheses is the average active core count per call).

| work per call | SpinBalanced wall | SpinBalanced CPU (cores) | SpinLowCPU wall | SpinLowCPU CPU (cores) |
| --- | ---: | ---: | ---: | ---: |
| noop | 2.70 µs ± 5% (2.57 µs–2.79 µs) | 7.96 µs ± 4% (7.63 µs–8.29 µs) (2.95×) | 57.63 µs ± 6% (56.59 µs–61.06 µs) | 72.00 µs ± 3% (71.21 µs–74.07 µs) (1.25×) |
| 1.1 µs | 3.78 µs ± 4% (3.63 µs–3.86 µs) | 11.19 µs ± 3% (10.82 µs–11.39 µs) (2.96×) | 59.40 µs ± 3% (58.43 µs–60.91 µs) | 73.55 µs ± 1% (72.88 µs–74.41 µs) (1.24×) |
| 1.5 µs | 4.33 µs ± 4% (4.15 µs–4.41 µs) | 12.81 µs ± 3% (12.39 µs–13.13 µs) (2.96×) | 59.81 µs ± 2% (58.65 µs–61.31 µs) | 73.72 µs ± 2% (73.14 µs–75.11 µs) (1.23×) |
| 10 µs | 13.69 µs ± 3% (13.43 µs–14.05 µs) | 40.57 µs ± 2% (40.10 µs–41.39 µs) (2.96×) | 66.49 µs ± 2% (65.44 µs–67.05 µs) | 82.32 µs ± 1% (81.55 µs–82.58 µs) (1.24×) |
| 15 µs | 18.41 µs ± 1% (18.28 µs–18.68 µs) | 54.73 µs ± 1% (54.33 µs–55.25 µs) (2.97×) | 70.61 µs ± 1% (69.93 µs–70.94 µs) | 86.44 µs ± 1% (85.96 µs–87.17 µs) (1.22×) |
| 104 µs | 126.10 µs ± 1% (125.31 µs–126.28 µs) | 308.48 µs ± 2% (301.48 µs–310.56 µs) (2.45×) | 171.94 µs ± 0% (171.20 µs–172.34 µs) | 195.93 µs ± 0% (195.27 µs–196.46 µs) (1.14×) |
| 1.1 ms | 1.2 ms ± 3% (1.2 ms–1.2 ms) | 1.3 ms ± 2% (1.3 ms–1.3 ms) (1.12×) | 1.2 ms ± 0% (1.1 ms–1.2 ms) | 1.2 ms ± 0% (1.2 ms–1.2 ms) (1.01×) |

**Concurrency sweep (`10 µs` work per call).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread for wall-clock and CPU time per call across `1/2/4/8` concurrent callers.

| callers | SpinBalanced wall | SpinBalanced CPU | SpinLowCPU wall | SpinLowCPU CPU |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 13.66 µs ± 2% (13.42 µs–13.84 µs) | 40.66 µs ± 1% (40.14 µs–41.22 µs) | 65.98 µs ± 2% (65.32 µs–67.27 µs) | 81.59 µs ± 1% (81.27 µs–82.42 µs) |
| 2 | 7.28 µs ± 6% (7.17 µs–7.75 µs) | 21.04 µs ± 4% (20.62 µs–21.90 µs) | 32.85 µs ± 2% (32.52 µs–33.65 µs) | 60.94 µs ± 2% (59.97 µs–62.17 µs) |
| 4 | 4.40 µs ± 8% (4.31 µs–4.76 µs) | 16.59 µs ± 3% (16.52 µs–17.09 µs) | 16.08 µs ± 1% (16.02 µs–16.29 µs) | 39.85 µs ± 1% (39.49 µs–40.29 µs) |
| 8 | 3.92 µs ± 13% (3.90 µs–4.44 µs) | 15.40 µs ± 3% (15.16 µs–15.88 µs) | 10.99 µs ± 3% (10.72 µs–11.30 µs) | 32.59 µs ± 6% (30.62 µs–33.19 µs) |

**Co-located goroutine wakeup latency.** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread for wakeup overshoot of a goroutine sleeping 200 µs alongside continuous serial Gusset calls.

| policy | wakeup overshoot | CPU time / cycle |
| --- | ---: | ---: |
| `SpinBalanced` | 893.57 µs ± 10% (800.07 µs–961.55 µs) | 3.2 ms ± 11% (2.9 ms–3.4 ms) |
| `SpinLowCPU` | 32.84 µs ± 3% (32.23 µs–33.75 µs) | 306.86 µs ± 1% (302.75 µs–307.39 µs) |

*Provenance: `spin-policy-linux-amd64-go1.27.5-rust1.100.1.txt` — host `vm` (Intel(R) Xeon(R) Processor @ 2.60GHz, linux/amd64), Go 1.27.5, Rust 1.100.1, recorded 2026-12-30.*
<!-- BENCHPLOT:END -->

Two things to read off the darwin/arm64 concurrency table. Blocking cgo's thread count tracks
concurrency; Gusset's tracks its pool, which is why the 2048 row costs Gusset
far fewer peak threads than it costs blocking cgo. Read both counts off that
row of the table; they are not typed here.

The wall-clock columns tell a clear story at high concurrency: raw cgo is
faster. On the committed darwin/arm64 sweep, raw cgo beats Gusset on all 6/6
samples at 512 concurrency by 6.29% (220.25 ms vs 234.10 ms median) and beats
Gusset on all 6/6 samples at 2048 concurrency by 10.03% (874.50 ms vs 962.21 ms
median) with 3.23× tighter spread (22.19 ms vs 71.64 ms). At lower concurrency
(32 and 128) the distributions overlap.

So do not adopt Gusset expecting higher throughput at high concurrency. You pay
roughly 6–10% wall-clock overhead in exchange for bounded OS threads (21 vs 255
peak threads at 2048 concurrency) and cooperative cancellation — one transport's
threads track your concurrency and the other's track your pool.

Thread high-water marks and RSS also move between recordings, so read the shape
rather than the digits there too.

### And the one that is less impressive than you'd expect

![Peak resident memory against concurrent in-flight calls](img/memory.svg)

Thread explosion is usually sold as a memory problem. Measured, it mostly is
not. Read the resident column of the darwin/arm64 table above: across the whole sweep the two
transports separate by roughly ten to fifteen megabytes, not the gigabytes the
thread count invites you to assume.

Reserved *virtual* address space is a different quantity and it does move. The
generated line under each concurrency table gives the growth for each transport
and the per-thread figure for each one that added enough threads to divide by.
On darwin/arm64 **both transports land on the same per-thread number**, which is what makes that recording worth
quoting where earlier ones were not. An isolated VSZ delta can be anything;
two independent arms agreeing on the division is a measurement. The Linux arms do
not agree with each other: SemCgo and Gusset add only one or two threads across
the sweep, too few to divide by.

What that number is *not* is a flat 8 MiB per thread across platforms. The usual
back-of-envelope — "every thread reserves an 8 MiB stack, so a few hundred
threads reserve a couple of gigabytes" — misses OS-specific mappings and arenas
(Linux glibc arenas, Darwin thread regions), so use the measured figure for this
platform and re-measure on yours rather than multiplying by 8 MiB.

None of it is RAM. Address space matters under `vm.overcommit_memory=2`, in some
cgroup and VM accounting, and on 32-bit, and nowhere else. The RSS column is
what your container's memory limit actually sees.

The real cost of a few hundred threads is scheduler pressure, thread-creation
latency spikes on the request path, and the 10,000-thread cliff. Budget for
those, not for the RAM.

---

## The decision, in one rule

> Use Gusset when per-call Rust work is **≥ ~100 µs** *and* in-flight concurrency
> can exceed `GOMAXPROCS`. Otherwise use raw cgo and keep the simplicity.

100 µs is not a cliff — it is where the trade stops being obviously bad. Gusset's
fixed cost is the noop row of the table above, serial and under parallel load,
and it moves between recordings. At 100 µs of work you are paying a few percent
of *the Rust call* serial and low tens of percent under load, which is usually a
low single-digit percent of the request around it. Decide against your request budget, not
against the call. Below ~10 µs under parallel load there is no budget in which
this works out.

Everything below is refinement of that rule.

---

## What switching actually saves

Not compute, and not memory. Be blunt about this, because most write-ups of
bounded-thread-pool designs are not.

At 2048 in-flight calls raw cgo beats Gusset on all 6/6 samples by 10.03%
(874.50 ms vs 962.21 ms median) with 3.23× tighter spread (22.19 ms vs
71.64 ms), and wins 6/6 at 512 concurrency by 6.29%. Same cores, no throughput
advantage — you pay roughly 6–10% wall time at high concurrency, so **the same
number of instances** (or slightly more if CPU-bound).
Peak RSS differs by a little over ten megabytes. There is no line in a cloud
bill that moves because you adopted Gusset. If someone shows you a business case
built on RAM savings, check which quantity they measured: a per-thread stack
figure estimates *reserved address space*, and address space is not memory. The
resident figure is the one your container limit enforces, and it moves by tens
of megabytes.

What you are buying is the failure mode. And the sharp edge is not the thread
count — it is this:

> **A goroutine inside a blocking cgo call cannot be cancelled.** Not by
> `context`, not by a deadline, not by `Close`. Go has no mechanism to interrupt
> it. It returns when Rust returns, and until then it holds a goroutine, an OS
> thread, and whatever request is waiting on it.

Gusset's caller parks on a Go channel instead, so a deadline releases it. The
work keeps running — cancellation is cooperative — but the *request tier* is
free, and the pool permit stays with the work, so nothing over-admits behind it.
That is the whole difference, and it only shows up on your worst day.
[`docs/why.md`](why.md) has the runtime mechanism in full.

### A worked example

Fictional, and the business inputs are assumptions you must replace with your
own — only the transport numbers are measured.

**Meridian**, a document-intelligence SaaS. Go API tier, Rust engine for PDF
extraction and tokenisation. 12 instances × 16 vCPU, 2,400 documents/sec at
peak. The Rust call is 35 ms at p50 and 900 ms at p99 — comfortably inside the
band where Gusset's low-tens-of-microseconds coordination costs nothing that
matters.

The problem is not the p99. It is the p99.999: roughly **1 document in 50,000**
has a pathological structure — a deeply nested or adversarially malformed PDF —
that takes the parser **20–40 seconds**. At 207M documents/day that is ~4,100 of
them, normally a trickle of about three a minute across the fleet.

Then one customer bulk-uploads 40,000 documents exported by a broken tool, and
several hundred pathological parses land on one instance inside a minute.

| | raw blocking cgo | Gusset |
| --- | --- | --- |
| Caller with a 2 s deadline | **ignores it** — no way to interrupt a cgo call | returns `context.DeadlineExceeded` at 2 s |
| Goroutines held | one per stuck parse, for 20–40 s | freed at the deadline |
| OS threads held | one per stuck parse | bounded by pool size |
| Client behaviour | request times out, server goroutine **stays stuck** → retry adds another → **amplification** | fast error → retry budget and backoff behave |
| Other Rust traffic on that instance | queues behind the stuck parses, indefinitely | pool is saturated too, so it queues — but each caller leaves at *its own* deadline |
| Non-Rust routes, health checks, load shedding | competing with hundreds of pinned threads | unaffected; no goroutine is pinned |
| Blast radius | instance becomes a black hole; LB sheds to peers, which receive the same uploads | instance degrades visibly and stays controllable |

Be clear about what the right-hand column is *not*. Gusset does not make the
pathological documents fast, and it does not keep serving Rust work while its
pool is full of 30-second parses — several hundred of those saturate a 32-worker
pool exactly as they saturate anything else. Cancellation is cooperative, so
unless the parser calls `ctx.check()` the work runs to completion either way.

What changes is that the failure is **bounded and visible instead of unbounded
and silent**: every caller leaves at its own deadline, no goroutine or OS thread
is pinned, queue depth is a number you can export, and the process stays healthy
enough to shed load and answer its health check. The cgo column is a cascade.
The Gusset column is a bad afternoon you can see on a dashboard.

**The arithmetic.** Everything here is an assumption except the transport
behaviour above:

- Assume this shape of incident costs a **90-minute partial outage** and happens
  **twice a year**.
- Assume Meridian is at **$400M ARR** ≈ $760/minute of revenue, and assume a
  partial outage impairs **40%** of it.
- → 90 × $760 × 0.40 × 2 ≈ **$55k/year** in direct revenue, before SLA credits,
  support load, and churn.

That is tens of thousands, not millions — at $400M ARR. **The number scales
linearly with revenue-per-minute.** Run the same two incidents at a company
doing $5B and the direct figure is ~$685k; make it four hours instead of ninety
minutes and you are past $1.8M. "Millions" is reachable, but only at a scale
where a single cascading outage is already a millions-scale event. Plug in your
own revenue-per-minute and your own incident history; do not take the headline.

**The second line item is usually larger, and it is engineering.** The normal
response to "our Go service dies when the Rust engine misbehaves" is to move
Rust out of process behind a gRPC or shared-memory sidecar. That is a real
project — assume 3 engineers for 6 months, ≈ **$1M** fully loaded — and it adds
a serialisation and transport cost to *every* call forever, where Gusset adds
tens of microseconds. If Gusset removes the reason to build that sidecar, that
is the largest
single number in this comparison. It is also the one to be most sceptical of:
it only counts if you would genuinely have built it.

**Where this stops being true.** If your engine can `SIGSEGV` — `unsafe` Rust, a
wrapped C/C++ library, a GPU driver — you need the separate process regardless,
and Gusset does not save you that project. It contains `panic!`, not signals.

---

## Average, commercial, enterprise

These are about **what you have to do differently**, not headcount or spend.
Most teams are a tier lower than their org chart suggests, and the tier can
differ per service inside one company.

### Average — evaluating, or a single-binary tool

*A CLI, a batch job, a side project, a single-tenant service. Concurrency at or
below core count.*

**You probably do not need Gusset.** Raw cgo is one function call and no
lifecycle. Reach for Gusset here only if you want the panic firewall for its own
sake: a `panic!` in your Rust engine returns an error instead of aborting the
process, and after it the handle refuses work rather than half-working.

If you do adopt it, the defaults are the whole configuration:

```go
h, err := gusset.Open(gusset.WithPoolSize(runtime.GOMAXPROCS(0)))
if err != nil {
	return err
}
defer h.Close()

ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
defer cancel()
out, err := h.Call(ctx, payload)
```

**What to watch:** nothing operational. Pin the version.

### Commercial — a production service with paying users

*Multi-tenant HTTP or gRPC, in-flight requests well above core count, running in
containers, someone carries a pager for it.* **This is what Gusset is for.**

Five things stop being defaults and become capacity decisions:

- **Pool size is your Rust concurrency limit *and* your queue depth.** It is not
  a performance dial — it is how many OS threads you are willing to own and how
  much work can be in flight before callers wait.
- **A full pool means `Submit` blocks until a permit frees.** That is
  backpressure working, and you should export it as a metric, not discover it as
  latency. A caller whose context expires while queued never reaches Rust at all.
- **Every call needs a deadline.** A context deadline bounds *the caller*; it
  does not stop the engine. Cancellation is cooperative — an engine that never
  calls `JobContext::check` runs to completion regardless, and the only thing
  the deadline changes is that nobody is blocked on it. Write `ctx.check()` into
  your engine's loops if you want the work to actually stop.
- **Payloads over 4 KiB need a `*Buffer`.** `Submit`/`Call` reject a `[]byte`
  longer than 4096 bytes rather than copying it; use `h.NewBuffer(n)` and
  `CallBuffer` above that. This is a hard error, not a slow path, so it shows up
  the first time real input arrives rather than in your load test.
- **Shutdown is two calls.** `gusset.Shutdown(budget)` drains with a bound, then
  `Close` each handle. `Close` requests cancellation and then *joins* its worker
  threads for at most 30 seconds. Cancellation is cooperative, so an engine that
  never calls `JobContext::check` can outlast that: `Close` then returns an error
  and the pool stays allocated in the background until the worker exits. Pick
  the `Shutdown` budget for your own deadline; the 30 seconds in `Close` is a
  backstop, not a tuning knob.
- **Pick the spin policy for your CPU quota.** By default (`gusset.SpinBalanced`),
  Gusset polls briefly on both the Go handoff and Rust worker queues to avoid
  OS wakeup latency on serial calls. Under tight Linux cgroup CPU quotas where
  spin-wait cycles trigger throttling or delay co-located goroutines, pass
  `gusset.WithSpinPolicy(gusset.SpinLowCPU)` so waiters, completion readers,
  and Rust workers park immediately. Dedicated-core services prioritizing
  low-concurrency wakeup latency can keep `SpinBalanced` or opt into
  `gusset.SpinLowLatency`. Compare the generated `SpinBalanced` vs `SpinLowCPU`
  wall-clock and `cpu-ns/op` tables above before choosing.

Wire `gusset.AdviseMemoryLimit` to your container limit so Go's heap budget
accounts for Rust's live bytes, and `gusset.Stats()` into your metrics.

### Enterprise — platform, regulated, or many teams

*Strict SLOs, a security review you must pass, several engines, an org-wide
standardisation decision, an answer required for "what happens when it breaks
at 3am".*

**Do not standardise on it yet.** Adopt it in one service, with a pinned version
and a named owner who reads the Rust. What is missing is not engineering care —
it is mileage:

- **v0.0.3, one adopter outside this repository.** Audits keep finding real
  defects: one made context deadlines decorative for any engine that does not
  cooperate, and v0.0.2 shipped a `WaitBuffer` write-after-free that v0.0.3
  fixes, in a tree that already had a large test suite and a detailed audit trail.
  That is a healthy audit and an immature codebase at the same time: the defects
  still being found are ones only real use surfaces. You would be early.
- **Linux and macOS only.** Windows, and every unix other than those two, is a
  `compile_error!`, not a gap. Completions travel
  in a Rust-owned ring, but a parked reader still waits on a POSIX pipe, and
  the signal protection is `sigaltstack`.
- **In-process is a fault domain, not a sandbox.** Gusset contains Rust
  `panic!`. It cannot contain `SIGSEGV`, `SIGBUS`, `std::process::abort`, a
  corrupt C library or a GPU driver fault — those take the Go process with them.
  If any engine uses `unsafe` Rust, wraps a C/C++ library, or touches a device
  driver, the right boundary is a separate process, and Gusset's Phase 4 answer
  to that depends on an iceoryx2 Go binding that has no merged code, tag or
  release yet: `eclipse-iceoryx/iceoryx2-go` was created on 2026-10-23 and holds
  only its initial commit, with its first pull request open (as of 2026-10-24).
  iceoryx2 itself ships C, C++, Python, Rust and C#.
- **No typed RPC.** Gusset moves bytes and an opcode. Schema is yours —
  Protobuf, FlatBuffers, `bincode`, or a hand-rolled layout.

---

## Go SIMD changes the "is it worth Rust?" question, not Gusset's overhead

Go 1.27 ships a portable `simd` package behind `GOEXPERIMENT=simd`, backed by
AVX/AVX2/AVX-512 on amd64 and Neon on arm64, and emulated elsewhere. It does not
speed up Gusset itself. Gusset's Go path is a semaphore, a poll of the
completion ring, and `copy()`, and the runtime's memmove is already vectorized. The whole suite
passes with the experiment enabled.

What it moves is the line in the table below. A data-parallel kernel that was
only fast in Rust can now be fast in Go, with no boundary at all.
`bench/simd_crossover_test.go` and `bench/seed/go/simd_crossover_test.go` (build
tag `goexperiment.simd`) run one kernel, sum of squares over bytes, across pure
Go scalar, Go portable SIMD, zero-copy `RawCgo` and `SemCgo`, and Gusset, and
check that they agree.

Each file holds 6 repetitions per arm, taken through `bench/record.sh` on a
4-vCPU Linux VM. The hosts differ: compare rows within one table, and read the
CPU from the provenance line under it. The raw certified files
(`simd-ring-multiversion.txt`, `simd-native.txt`, `simd-sse2.txt`,
`simd-copyin-linux-amd64-go1.27.0-rust1.100.1.txt`, and
`simd-cgo-linux-amd64-go1.27.5-rust1.100.1.txt`) live under
[`bench/results/linux-amd64-vm/`](../bench/results/linux-amd64-vm/README.md).
The tables below are generated by `tools/benchplot` and checked by `make docs-check`:

<!-- BENCHPLOT-SIMD:BEGIN -->
<!-- Generated by `make docs` (tools/benchplot). Do not edit by hand. -->

**Go scalar vs Go SIMD (`GOEXPERIMENT=simd`) vs Gusset → Rust (multiversioned).** Medians and 95% confidence intervals from `bench/results/linux-amd64-vm/simd-ring-multiversion.txt`. For 64 KiB and 1 MiB inputs, `Gusset (copy)` copies `in` into a reusable Rust `Buffer` inside the timed loop (symmetric with Go's input slice), while `Gusset (zero-copy)` submits a pre-filled `Buffer`.

| Input | Go scalar | Go SIMD | Gusset (copy) | Gusset (zero-copy) |
| --- | ---: | ---: | ---: | ---: |
| 256 B | 154.30 ns ± 1% | 93.94 ns ± 4% | 3.75 µs ± 6% | — (inline) |
| 4000 B | 2.26 µs ± 1% | 1.27 µs ± 1% | 5.08 µs ± 8% | — (inline) |
| 64 KiB | 36.70 µs ± 1% | 20.37 µs ± 1% | 18.05 µs ± 10% | 8.10 µs ± 3% |
| 1 MiB | 602.54 µs ± 1% | 332.43 µs ± 1% | 421.95 µs ± 63% | 97.63 µs ± 3% |

*Provenance: `simd-ring-multiversion.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), recorded 2026-12-14.*

At 1 MiB on this host, median throughput is **1.74 GB/s** for Go scalar, **3.15 GB/s** for Go SIMD, **2.49 GB/s** for Gusset (copy), and **10.74 GB/s** for Gusset (zero-copy).

**Rust kernel build baselines on the same host.** Baseline x86-64 SSE2 (`simd-sse2.txt`), `-C target-cpu=native` (`simd-native.txt`), and the default runtime-multiversioned build (`simd-ring-multiversion.txt`), medians and 95% confidence intervals:

| Input | Mode | Baseline x86-64 (SSE2) | `-C target-cpu=native` | Multiversioned (default) |
| --- | --- | ---: | ---: | ---: |
| 64 KiB | Gusset (copy) | 26.55 µs ± 10% | 22.71 µs ± 59% | 18.05 µs ± 10% |
| 64 KiB | Gusset (zero-copy) | 18.09 µs ± 5% | 8.12 µs ± 9% | 8.10 µs ± 3% |
| 1 MiB | Gusset (copy) | 548.39 µs ± 4% | 399.65 µs ± 4% | 421.95 µs ± 63% |
| 1 MiB | Gusset (zero-copy) | 303.12 µs ± 5% | 97.00 µs ± 2% | 97.63 µs ± 3% |

*Provenance: `simd-sse2.txt` + `simd-native.txt` + `simd-ring-multiversion.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), recorded 2026-12-14.*

**Per-call buffer allocation + copy-in (`GussetCopyIn`, AVX2).** Unlike `Gusset (copy)` above (which reuses one `Buffer`), `GussetCopyIn` allocates a fresh `Buffer`, copies input bytes, submits, waits, and frees on every call. Cells show `median (min–max)`.

| Input | Go scalar | Go SIMD | Gusset → Rust (zero-copy) | Gusset → Rust (copy-in) |
| --- | ---: | ---: | ---: | ---: |
| 256 B | 176.00 ns (174.10 ns–179.40 ns) | 93.78 ns (93.06 ns–95.45 ns) | 3.69 µs (3.61 µs–3.91 µs) | 4.11 µs (3.94 µs–4.37 µs) |
| 4 KB | 2.62 µs (2.61 µs–2.63 µs) | 1.29 µs (1.27 µs–1.30 µs) | 4.80 µs (4.59 µs–4.97 µs) | 8.59 µs (7.96 µs–9.27 µs) |
| 64 KiB | 42.79 µs (42.61 µs–54.53 µs) | 24.87 µs (20.22 µs–30.79 µs) | 8.19 µs (8.05 µs–8.49 µs) | 23.95 µs (21.60 µs–26.63 µs) |
| 1 MiB | 697.08 µs (692.18 µs–713.29 µs) | 331.77 µs (330.45 µs–361.34 µs) | 97.55 µs (96.57 µs–100.26 µs) | 539.77 µs (531.31 µs–576.21 µs) |

*Provenance: `simd-copyin-linux-amd64-go1.27.0-rust1.100.1.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), Go 1.27.0, Rust 1.100.1, recorded 2026-12-18.*

**Serial SIMD with zero-copy cgo baselines (`RawCgo`, `SemCgo`).** Medians and 95% confidence intervals from `bench/results/linux-amd64-vm/simd-cgo-linux-amd64-go1.27.5-rust1.100.1.txt`. The Rust arms all run the same 4096-byte-chunked `sum_squares` kernel; `RawCgo` and `SemCgo` pass the Go slice pointer directly without copying.

| Input | Go scalar | Go SIMD | RawCgo | SemCgo | Gusset (copy) | Gusset (zero-copy) | Gusset (copy-in) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 256 B | 145.75 ns ± 1% | 29.63 ns ± 3% | 46.34 ns ± 1% | 92.25 ns ± 1% | 3.14 µs ± 6% | — (inline) | — (inline) |
| 4000 B | 2.20 µs ± 1% | 246.40 ns ± 1% | 177.60 ns ± 1% | 223.55 ns ± 1% | 3.81 µs ± 4% | — (inline) | — (inline) |
| 64 KiB | 35.81 µs ± 0% | 3.66 µs ± 1% | 2.30 µs ± 1% | 2.40 µs ± 11% | 12.57 µs ± 4% | 5.21 µs ± 4% | 14.24 µs ± 6% |
| 1 MiB | 579.03 µs ± 0% | 59.62 µs ± 1% | 36.43 µs ± 1% | 36.88 µs ± 1% | 309.60 µs ± 7% | 42.18 µs ± 3% | 457.31 µs ± 2% |

At 1 MiB (serial), median throughput is **1.81 GB/s** (Go scalar), **17.59 GB/s** (Go SIMD), **28.79 GB/s** (RawCgo), **28.43 GB/s** (SemCgo), **3.39 GB/s** (Gusset copy), **24.86 GB/s** (Gusset zero-copy), and **2.29 GB/s** (Gusset copy-in).

**Serial 1 MiB CPU time and allocations.**

| Transport | Wall time (ns/op) | CPU time (cpu-ns/op) | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| Go scalar | 579.03 µs ± 0% | 581.56 µs ± 0% | 0 | 0 |
| Go SIMD | 59.62 µs ± 1% | 59.86 µs ± 1% | 0 | 0 |
| RawCgo | 36.43 µs ± 1% | 41.54 µs ± 5% | 0 | 0 |
| SemCgo | 36.88 µs ± 1% | 40.30 µs ± 4% | 0 | 0 |
| Gusset (copy) | 309.60 µs ± 7% | 491.88 µs ± 4% | 8 | 1 |
| Gusset (zero-copy) | 42.18 µs ± 3% | 124.17 µs ± 2% | 8 | 1 |
| Gusset (copy-in) | 457.31 µs ± 2% | 641.91 µs ± 2% | 144 | 4 |

**Parallel SIMD with zero-copy cgo baselines (all cores busy).** Medians and 95% confidence intervals from `bench/results/linux-amd64-vm/simd-cgo-linux-amd64-go1.27.5-rust1.100.1.txt` (`BenchmarkSumSquaresParallel`).

| Input | Go scalar | Go SIMD | RawCgo | SemCgo | Gusset (copy) | Gusset (zero-copy) | Gusset (copy-in) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 256 B | 36.89 ns ± 1% | 7.45 ns ± 1% | 14.93 ns ± 8% | 150.45 ns ± 3% | 2.31 µs ± 3% | — (inline) | — (inline) |
| 4000 B | 548.90 ns ± 0% | 61.97 ns ± 1% | 55.36 ns ± 6% | 218.35 ns ± 2% | 3.72 µs ± 4% | — (inline) | — (inline) |
| 64 KiB | 8.99 µs ± 1% | 926.80 ns ± 0% | 723.30 ns ± 2% | 746.05 ns ± 3% | 6.08 µs ± 4% | 2.37 µs ± 6% | 8.03 µs ± 18% |
| 1 MiB | 144.76 µs ± 1% | 16.31 µs ± 4% | 12.28 µs ± 6% | 12.60 µs ± 2% | 97.59 µs ± 3% | 15.69 µs ± 9% | 197.18 µs ± 9% |

**Parallel 1 MiB CPU time and allocations.**

| Transport | Wall time (ns/op) | CPU time (cpu-ns/op) | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| Go scalar | 144.76 µs ± 1% | 577.88 µs ± 1% | 0 | 0 |
| Go SIMD | 16.31 µs ± 4% | 65.16 µs ± 4% | 0 | 0 |
| RawCgo | 12.28 µs ± 6% | 41.46 µs ± 5% | 0 | 0 |
| SemCgo | 12.60 µs ± 2% | 42.89 µs ± 1% | 0 | 0 |
| Gusset (copy) | 97.59 µs ± 3% | 302.50 µs ± 2% | 8 | 1 |
| Gusset (zero-copy) | 15.69 µs ± 9% | 61.40 µs ± 8% | 8 | 1 |
| Gusset (copy-in) | 197.18 µs ± 9% | 588.13 µs ± 6% | 146 | 4 |

**Fastest arm when the input is a Go slice.** The arm with the lowest median, then every arm whose 95% confidence interval overlaps its. `Gusset (zero-copy)` is left out because its input is already in a Rust `Buffer`.

| Input | Serial | Parallel |
| --- | --- | --- |
| 256 B | Go SIMD | Go SIMD |
| 4000 B | RawCgo | RawCgo |
| 64 KiB | RawCgo | RawCgo, SemCgo |
| 1 MiB | RawCgo, SemCgo | RawCgo, SemCgo |

*Provenance: `simd-cgo-linux-amd64-go1.27.5-rust1.100.1.txt` — host `vm` (Intel(R) Xeon(R) Processor @ 2.60GHz, linux/amd64), Go 1.27.5, Rust 1.100.1, recorded 2026-12-30.*
<!-- BENCHPLOT-SIMD:END -->

- **For a Go-owned slice, compare against Go SIMD and zero-copy raw cgo.** The
  "Fastest arm" table above names the winner per input size on its host. Go SIMD
  crosses no boundary, so it is strongest on small inputs. `RawCgo` and `SemCgo`
  pay one cgo call, pass `&in[0]` directly (`#cgo noescape`, `#cgo nocallback`)
  and then run the Rust kernel at the widest vector width the CPU has.
- **Gusset costs more than raw cgo on the same Go-owned slice.** It adds a copy
  into a Rust `Buffer` and a hand-off to a worker. `Gusset (copy-in)` also
  allocates and frees the `Buffer` on every call. What that buys is the panic
  firewall, deadlines and a bounded thread count, not speed.
- **Zero-copy `Buffer` ownership removes the copy.** When the input already lives
  in a Rust-owned `Buffer`, compare the `Gusset (zero-copy)` column: only the
  hand-off is left, and it matters less as the input grows. See
  [adoption](adoption.md#4-use-the-handle).
- **An overflow check in the hot loop undoes all of this.** With
  `overflow-checks = true` in the release profile, as here, `.sum()` keeps the
  Rust loop scalar whatever the target features are. Where a bound rules
  overflow out, fold with `wrapping_add`, and check cancellation once per chunk.
- **Thread growth is not in these tables.** `b.RunParallel` runs `GOMAXPROCS`
  callers, which cannot show it. `BenchmarkThreadScaling` above measures it.
- **Runtime multiversioning matches `-C target-cpu=native` without giving up
  portability.** Compare the `Baseline x86-64 (SSE2)`, `-C target-cpu=native`,
  and `Multiversioned (default)` columns in the generated table above: all three
  were recorded on the same host via `bench/record.sh`.
- **The experiment is an experiment.** Its API can change between releases, and
  its docs list known bugs: reflection calls and SIMD-dependent global
  initializers don't work. Keep SIMD kernels behind the `goexperiment.simd`
  build tag with a scalar fallback, as the benchmark does.

Run it yourself (verify parity first, then record through `bench/record.sh`):

```sh
make build test-simd-parity
GOEXPERIMENT=simd go test ./bench -run '^TestSIMDSumSquaresMatchesScalarAndRust$' -count=1
GOEXPERIMENT=simd RECORD_DIR=bench/seed/go RECORD_PKG=. bench/record.sh bench/results/linux-amd64-vm/simd-cgo-linux-amd64-go1.27.5-rust1.100.1.txt 250ms 6 \
  '^BenchmarkSumSquares$/^256B$' '^BenchmarkSumSquares$/^4000B$' '^BenchmarkSumSquares$/^65536B$' '^BenchmarkSumSquares$/^1048576B$' \
  '^BenchmarkSumSquaresParallel$/^256B$/^GoScalar$' '^BenchmarkSumSquaresParallel$/^256B$/^GoSIMD$' '^BenchmarkSumSquaresParallel$/^256B$/^RawCgo$' '^BenchmarkSumSquaresParallel$/^256B$/^SemCgo$' '^BenchmarkSumSquaresParallel$/^256B$/^Gusset$' \
  '^BenchmarkSumSquaresParallel$/^4000B$/^GoScalar$' '^BenchmarkSumSquaresParallel$/^4000B$/^GoSIMD$' '^BenchmarkSumSquaresParallel$/^4000B$/^RawCgo$' '^BenchmarkSumSquaresParallel$/^4000B$/^SemCgo$' '^BenchmarkSumSquaresParallel$/^4000B$/^Gusset$' \
  '^BenchmarkSumSquaresParallel$/^65536B$/^GoScalar$' '^BenchmarkSumSquaresParallel$/^65536B$/^GoSIMD$' '^BenchmarkSumSquaresParallel$/^65536B$/^RawCgo$' '^BenchmarkSumSquaresParallel$/^65536B$/^SemCgo$' '^BenchmarkSumSquaresParallel$/^65536B$/^Gusset' \
  '^BenchmarkSumSquaresParallel$/^1048576B$/^GoScalar$' '^BenchmarkSumSquaresParallel$/^1048576B$/^GoSIMD$' '^BenchmarkSumSquaresParallel$/^1048576B$/^RawCgo$' '^BenchmarkSumSquaresParallel$/^1048576B$/^SemCgo$' '^BenchmarkSumSquaresParallel$/^1048576B$/^Gusset'
make docs
```

---

## When it is the wrong tool

| Situation | Use instead |
| --- | --- |
| Per-call work under ~10 µs | Pure Go, or raw cgo |
| A data-parallel kernel whose input starts in Go memory and stays below the copy-included SIMD crossover (see the generated SIMD table above) | Pure Go with `simd` (Go 1.27, `GOEXPERIMENT=simd`), or zero-copy raw cgo; see above |
| Concurrency at or below `GOMAXPROCS` | Raw cgo |
| Engine can segfault (`unsafe`, C libs, GPU) | A separate process |
| You need Windows | Not Gusset — it will not compile |
| You want generated types across the boundary | `uniffi-bindgen-go` or Protobuf, *over* Gusset's transport |
| You want a sandbox for untrusted code | WebAssembly (an in-process fault domain, at a cost in native speed that depends on the runtime and workload) |

---

## How to decide in an afternoon

1. Measure your Rust call's duration under realistic input. One number.
2. Measure your service's p99 in-flight concurrency for that call. One number.
3. Put them on the two charts above.
4. If you are in the "few percent" band on the first and above `GOMAXPROCS` on
   the second, run `make bench-crossover` on your own hardware and confirm the
   shape holds there.

If step 3 says raw cgo, take raw cgo. Fewer moving parts is a real feature, and
this page exists to talk you out of Gusset as readily as into it.
