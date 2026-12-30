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
darwin/arm64 concurrency sweep on Go 1.27.1 / Rust 1.98.0, the Linux x86-64
crossover, concurrency, and payload datasets on Go 1.27.5 / Rust 1.100.1, and
the Linux x86-64 SIMD copy-in dataset on Go 1.27.0 / Rust 1.100.1.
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

The Linux x86-64 crossover table also includes four baselines alongside raw cgo
and Gusset (the darwin/arm64 recording predates them):
**PureGo** (the exact same `rs_spin` loop compiled as Go), **SemCgo** (raw cgo
behind a buffered-channel semaphore sized to `poolSize()`), **DirectIPC** (a
minimal binary-pipe out-of-process worker running `rs_spin` directly without
nesting `gusset.Handle`, spawning per-request goroutines, or arming per-write
cancellation watchers), and **IsolateIPC** (the `internal/isolate` prototype,
which nests a full `gusset.Handle` inside the worker, spawns a goroutine per
request, and copies payloads through pipes).
PureGo measures the boundary directly rather than inferring it from the noop row:
below ~1 µs, plain Go beats every FFI transport because it crosses no boundary at
all; once the spin loop dominates (~12 µs and up), PureGo, raw cgo, and SemCgo
converge on the work itself. SemCgo shows what a five-line Go channel semaphore
buys: it bounds OS threads nearly as tightly as Gusset at a fraction of the
per-call overhead. If a thread cap is all you need, SemCgo is enough. Reach for
Gusset when you also need its panic firewall (catching Rust panics instead of
aborting the Go process), cooperative cancellation and deadline release (freeing
the caller goroutine without waiting for Rust to return), and dedicated worker
thread isolation.

For out-of-process isolation (when native code can `SIGSEGV` or `SIGABRT`), read
both out-of-process columns in the Linux x86-64 table below together: on a noop
call, **DirectIPC** measures **75.67 µs ± 17% (68.73 µs–88.86 µs)** serial and
**44.55 µs ± 6% (42.88 µs–47.06 µs)** at 4 goroutines, whereas **IsolateIPC**
measures **328.88 µs ± 24% (310.07 µs–406.46 µs)** serial and **99.92 µs ± 10%
(91.67 µs–109.89 µs)** at 4 goroutines — most of `IsolateIPC`'s extra cost is
its nested `gusset.Handle` and per-request goroutine, not raw pipe IPC itself.
Under 32 → 2048 concurrent ~12 ms calls, `DirectIPC` keeps host OS threads flat
at **8 ± 12% (8–9)** (matching Gusset's **8 ± 6% (8–9)** against raw cgo's
**61 ± 18% (57–72)**; the worker process owns its own address space and threads)
while trailing on wall clock (**8.43 s ± 1%** vs **7.47 s ± 2%** for Gusset and
**6.63 s ± 5%** for raw cgo). For large payloads (64 B to 1 MiB), `internal/isolate`
copies every payload through the kernel pipe (**1,048,890 B/op** on the host Go
heap at 1 MiB) and says nothing about shared-memory ring transports such as
iceoryx2 (see [`docs/ipc.md`](ipc.md#prototype-2026-10-08)); `ipc`'s POSIX
file-backed shared-memory `CallBuffer` cuts 1 MiB host Go-heap allocations to
**2,026 B/op**, but its per-response temp-file `open`/`mmap`/`unlink` cycle
currently trails pipe-copied `internal/isolate` on latency (**5.5 ms ± 21%** vs
**2.8 ms ± 10%**, and **292.21 µs ± 15%** for in-process Gusset). Gusset sets no
target ratio to raw cgo on small calls: it caps overhead rather than removing it,
and this page reports where the measured line falls instead of claiming it clears
a bar.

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

Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **14.2 GiB** for blocking cgo and **643 MiB** for Gusset, over 226 and 10 extra OS threads — **64 MiB and 64 MiB per thread** respectively.

**Cost per call, by how much work the call does (linux/amd64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread. Every transport runs the identical `rs_spin` integer loop, so the difference is transport alone.

| work per call | PureGo, serial | RawCgo, serial | SemCgo, serial | Gusset, serial | DirectIPC, serial | IsolateIPC, serial | Gusset/RawCgo | PureGo, 4 goroutines | RawCgo, 4 goroutines | SemCgo, 4 goroutines | Gusset, 4 goroutines | DirectIPC, 4 goroutines | IsolateIPC, 4 goroutines | Gusset/RawCgo |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| noop | 1.64 ns ± 4% (1.59 ns–1.71 ns) | 61.70 ns ± 3% (59.96 ns–63.52 ns) | 127.80 ns ± 4% (126.30 ns–132.50 ns) | 3.67 µs ± 24% (3.42 µs–4.56 µs) | 75.67 µs ± 17% (68.73 µs–88.86 µs) | 328.88 µs ± 24% (310.07 µs–406.46 µs) | 59.5× | 0.51 ns ± 1% (0.51 ns–0.52 ns) | 17.44 ns ± 8% (17.05 ns–18.91 ns) | 169.70 ns ± 11% (162.80 ns–188.20 ns) | 2.96 µs ± 6% (2.80 µs–3.13 µs) | 44.55 µs ± 6% (42.88 µs–47.06 µs) | 99.92 µs ± 10% (91.67 µs–109.89 µs) | 170× |
| 1 µs | 1.31 µs ± 3% (1.27 µs–1.33 µs) | 1.36 µs ± 3% (1.31 µs–1.37 µs) | 1.40 µs ± 4% (1.39 µs–1.45 µs) | 6.03 µs ± 13% (5.27 µs–6.27 µs) | 80.16 µs ± 14% (71.65 µs–91.69 µs) | 324.97 µs ± 7% (315.29 µs–347.33 µs) | 4.45× | 331.00 ns ± 2% (327.90 ns–337.40 ns) | 442.75 ns ± 12% (417.60 ns–495.10 ns) | 672.60 ns ± 14% (597.30 ns–767.50 ns) | 3.04 µs ± 11% (2.80 µs–3.37 µs) | 45.90 µs ± 22% (44.37 µs–55.82 µs) | 98.00 µs ± 7% (90.82 µs–100.82 µs) | 6.87× |
| 1 µs | 1.89 µs ± 7% (1.87 µs–2.02 µs) | 1.93 µs ± 5% (1.91 µs–2.03 µs) | 1.99 µs ± 2% (1.96 µs–2.03 µs) | 6.43 µs ± 8% (5.99 µs–6.97 µs) | 82.00 µs ± 13% (71.20 µs–87.14 µs) | 340.46 µs ± 9% (320.84 µs–371.24 µs) | 3.33× | 479.75 ns ± 2% (477.10 ns–487.60 ns) | 635.55 ns ± 5% (607.70 ns–665.90 ns) | 748.70 ns ± 13% (693.20 ns–848.20 ns) | 3.30 µs ± 11% (2.95 µs–3.49 µs) | 46.75 µs ± 11% (44.12 µs–51.81 µs) | 96.73 µs ± 7% (93.63 µs–103.65 µs) | 5.19× |
| 12 µs | 12.98 µs ± 4% (12.84 µs–13.50 µs) | 12.98 µs ± 4% (12.91 µs–13.53 µs) | 13.10 µs ± 2% (12.87 µs–13.24 µs) | 21.01 µs ± 34% (19.84 µs–28.23 µs) | 96.18 µs ± 9% (90.45 µs–105.29 µs) | 357.27 µs ± 3% (346.80 µs–368.96 µs) | 1.62× | 3.28 µs ± 8% (3.23 µs–3.54 µs) | 4.27 µs ± 3% (4.16 µs–4.40 µs) | 4.18 µs ± 15% (4.14 µs–4.79 µs) | 6.67 µs ± 48% (5.38 µs–9.86 µs) ⚠ 67.1% | 63.15 µs ± 32% (55.76 µs–83.22 µs) | 106.41 µs ± 10% (103.13 µs–116.52 µs) | 1.56× |
| 18 µs | 19.34 µs ± 10% (18.79 µs–21.28 µs) | 19.37 µs ± 6% (18.74 µs–20.53 µs) | 18.90 µs ± 2% (18.58 µs–19.06 µs) | 31.62 µs ± 20% (25.40 µs–35.17 µs) | 103.15 µs ± 7% (95.70 µs–106.89 µs) | 354.93 µs ± 15% (345.96 µs–406.71 µs) | 1.63× | 4.74 µs ± 2% (4.70 µs–4.82 µs) | 6.25 µs ± 4% (5.98 µs–6.38 µs) | 6.52 µs ± 6% (6.33 µs–6.92 µs) | 10.34 µs ± 14% (8.85 µs–11.65 µs) | 57.17 µs ± 16% (49.90 µs–66.20 µs) | 108.94 µs ± 5% (103.00 µs–113.63 µs) | 1.66× |
| 126 µs | 132.60 µs ± 2% (130.75 µs–135.19 µs) | 141.47 µs ± 2% (138.17 µs–144.86 µs) | 130.25 µs ± 3% (128.07 µs–134.08 µs) | 164.74 µs ± 7% (159.01 µs–176.07 µs) | 251.08 µs ± 6% (236.12 µs–252.48 µs) | 507.44 µs ± 14% (483.41 µs–579.71 µs) | 1.16× | 32.43 µs ± 2% (32.13 µs–33.13 µs) | 38.69 µs ± 4% (37.07 µs–40.31 µs) | 40.11 µs ± 5% (38.02 µs–42.01 µs) | 67.43 µs ± 8% (62.74 µs–72.54 µs) | 101.95 µs ± 5% (97.70 µs–106.64 µs) | 152.74 µs ± 11% (148.28 µs–169.99 µs) | 1.74× |
| 1.3 ms | 1.3 ms ± 3% (1.3 ms–1.3 ms) | 1.3 ms ± 6% (1.3 ms–1.4 ms) | 1.3 ms ± 1% (1.3 ms–1.3 ms) | 1.5 ms ± 7% (1.5 ms–1.6 ms) | 1.5 ms ± 3% (1.5 ms–1.5 ms) | 1.8 ms ± 4% (1.8 ms–1.9 ms) | 1.18× | 328.21 µs ± 1% (325.47 µs–333.04 µs) | 335.94 µs ± 1% (334.77 µs–338.36 µs) | 346.99 µs ± 3% (340.30 µs–357.31 µs) | 381.66 µs ± 19% (375.44 µs–452.35 µs) | 543.67 µs ± 11% (484.86 µs–595.67 µs) | 532.00 µs ± 5% (519.33 µs–556.04 µs) | 1.14× |

> **High-variance rows** (`⚠` marks `(max − min) / median ≥ 50%`):
> - `BenchmarkCrossoverParallel/Gusset/10000it-12us`: median 6.67 µs, range 5.38 µs–9.86 µs (**67.1%** spread across 6 samples)

*Provenance: `transport-linux-amd64-go1.27.5-rust1.100.1.txt` + `isolate-linux-amd64-go1.27.5-rust1.100.1.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), Go 1.27.5, Rust 1.100.1, recorded 2026-12-30.*

**Where the crossover is.** The ratio is Gusset's median over raw cgo's median on the same work, the ratio column above. A limit holds *from* an arm when that arm and every larger one is within it, so one lucky size does not count as a crossover; when an arm's 95% confidence interval upper bound (Gusset high ÷ raw cgo low) still crosses the limit, the cell says so.

| | within 2× of raw cgo | within 1.1× of raw cgo | Gusset ahead of raw cgo |
| --- | --- | --- | --- |
| serial | from 12 µs (1.62×; 95% CI up to 2.19× crosses 2×); not at 1 µs (3.33×) | no arm; the largest, 1.3 ms, is 1.18× | none of the 7 arms |
| 4 goroutines | from 12 µs (1.56×; 95% CI up to 2.37× crosses 2×); not at 1 µs (5.19×) | no arm; the largest, 1.3 ms, is 1.14× | none of the 7 arms |

The arms recorded are noop, 1 µs, 1 µs, 12 µs, 18 µs, 126 µs and 1.3 ms, 6 repetitions each. A crossover is bracketed by those arms, not interpolated between them.

**Cost of concurrency (linux/amd64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread over the committed sweep, each transport in its own process.

| in-flight calls | peak threads, cgo | peak threads, SemCgo | peak threads, Gusset | peak threads, DirectIPC | peak RSS, cgo | peak RSS, SemCgo | peak RSS, Gusset | peak RSS, DirectIPC | wall clock, cgo | wall clock, SemCgo | wall clock, Gusset | wall clock, DirectIPC |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 32 | 34 ± 10% (30–35) | 11 ± 9% (11–12) | 7 ± 14% (7–8) | 7 ± 14% (7–8) | 8.7 MiB ± 3% (8.6–9.0) | 8.5 MiB ± 2% (8.4–8.7) | 9.1 MiB ± 4% (8.9–9.4) | 8.4 MiB ± 2% (8.2–8.5) | 116.5 ms ± 5% (113.4 ms–122.9 ms) | 127.0 ms ± 13% (123.9 ms–143.1 ms) | 122.5 ms ± 5% (121.8 ms–128.2 ms) | 134.8 ms ± 6% (132.8 ms–143.1 ms) |
| 128 | 54 ± 7% (51–57) | 11 ± 9% (11–12) | 8 ± 12% (7–8) | 7 ± 14% (7–8) | 10.0 MiB ± 2% (10.0–10.3) | 9.9 MiB ± 1% (9.8–10.0) | 10.7 MiB ± 3% (10.6–11.0) | 9.7 MiB ± 1% (9.6–9.8) | 430.3 ms ± 2% (426.7 ms–438.1 ms) | 493.1 ms ± 3% (488.5 ms–507.0 ms) | 475.4 ms ± 0% (473.1 ms–477.2 ms) | 533.0 ms ± 2% (526.9 ms–542.4 ms) |
| 512 | 56 ± 10% (52–61) | 12 ± 8% (12–13) | 8 ± 0% (8–8) | 8 ± 0% (8–8) | 11.4 MiB ± 3% (11.1–11.6) | 13.1 MiB ± 2% (12.9–13.2) | 14.4 MiB ± 2% (14.2–14.6) | 12.9 MiB ± 2% (12.7–12.9) | 1.68 s ± 1% (1.66 s–1.68 s) | 1.96 s ± 1% (1.94 s–1.97 s) | 1.89 s ± 14% (1.87 s–2.16 s) | 2.12 s ± 2% (2.11 s–2.17 s) |
| 2048 | 61 ± 18% (57–72) | 12 ± 8% (12–13) | 8 ± 6% (8–9) | 8 ± 12% (8–9) | 15.7 MiB ± 2% (15.5–15.9) | 16.3 MiB ± 2% (16.1–16.5) | 21.7 MiB ± 1% (21.4–21.9) | 16.2 MiB ± 2% (16.0–16.4) | 6.63 s ± 5% (6.60 s–6.96 s) | 7.92 s ± 3% (7.73 s–7.97 s) | 7.47 s ± 2% (7.46 s–7.65 s) | 8.43 s ± 1% (8.33 s–8.53 s) |

*Provenance: `scaling-rawcgo-linux-amd64-go1.27.5-rust1.100.1.txt` + `scaling-semcgo-linux-amd64-go1.27.5-rust1.100.1.txt` + `scaling-gusset-linux-amd64-go1.27.5-rust1.100.1.txt` + `scaling-directipc-linux-amd64-go1.27.5-rust1.100.1.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), Go 1.27.5, Rust 1.100.1, recorded 2026-12-30.*

Across that sweep (32 → 2048 in-flight calls) reserved *virtual* address space grew by **220 MiB** for blocking cgo, **72 MiB** for SemCgo, **144 MiB** for Gusset, and **72 MiB** for DirectIPC, over 28, 1, 2, and 1 extra OS threads — **8 MiB, 72 MiB, 96 MiB, and 72 MiB per thread** respectively.

**Payload scaling: `ipc` shared memory vs pipe-copied `internal/isolate` vs in-process Gusset (linux/amd64).** Medians with 95% confidence intervals (`± %`) and `(min–max)` spread across 64 B to 1 MiB payloads.

| payload | Gusset (in-process) | `ipc` SHM (`CallBuffer`, reuse) | `ipc` SHM (`NewBuffer`+`CallBuffer`) | `ipc` SHM (`Submit`+`WaitBuffer`) | `internal/isolate` (pipe copy) |
| --- | ---: | ---: | ---: | ---: | ---: |
| 64 B | 5.10 µs ± 16% (4.47 µs–5.90 µs) | 299.75 µs ± 12% (265.02 µs–327.57 µs) | 462.97 µs ± 12% (442.94 µs–516.42 µs) | 293.09 µs ± 5% (278.26 µs–309.21 µs) | 338.60 µs ± 67% (308.26 µs–564.61 µs) ⚠ 75.7% |
| 4 KiB | 10.56 µs ± 22% (10.34 µs–12.93 µs) | 356.75 µs ± 12% (331.33 µs–398.10 µs) | 508.28 µs ± 6% (497.84 µs–538.23 µs) | 352.15 µs ± 10% (329.66 µs–386.46 µs) | 321.67 µs ± 4% (308.71 µs–334.02 µs) |
| 64 KiB | 16.92 µs ± 38% (13.78 µs–23.42 µs) ⚠ 57.0% | 744.09 µs ± 13% (649.81 µs–825.10 µs) | 938.65 µs ± 18% (915.48 µs–1.1 ms) | 715.22 µs ± 22724% (662.05 µs–163.2 ms) ⚠ 22731.8% | 411.45 µs ± 8% (401.44 µs–446.37 µs) |
| 256 KiB | 40.63 µs ± 73% (35.00 µs–70.13 µs) ⚠ 86.5% | 1.3 ms ± 9% (1.2 ms–1.3 ms) | 1.8 ms ± 11% (1.6 ms–1.9 ms) | 1.2 ms ± 6% (1.1 ms–1.3 ms) | 939.70 µs ± 8% (880.00 µs–1.0 ms) |
| 1 MiB | 292.21 µs ± 15% (258.32 µs–335.01 µs) | 5.5 ms ± 21% (4.8 ms–6.6 ms) | 7.5 ms ± 16% (6.3 ms–8.2 ms) | 6.7 ms ± 11% (6.2 ms–7.4 ms) | 2.8 ms ± 10% (2.5 ms–3.0 ms) |

> **High-variance rows** (`⚠` marks `(max − min) / median ≥ 50%`):
> - `BenchmarkProcCallPayloadScaling/64B`: median 338.60 µs, range 308.26 µs–564.61 µs (**75.7%** spread across 6 samples)
> - `BenchmarkInProcPayloadScaling/64KiB`: median 16.92 µs, range 13.78 µs–23.42 µs (**57.0%** spread across 6 samples)
> - `BenchmarkProcSubmitWaitBufferPayloadScaling/64KiB`: median 715.22 µs, range 662.05 µs–163.2 ms (**22731.8%** spread across 6 samples)
> - `BenchmarkInProcPayloadScaling/256KiB`: median 40.63 µs, range 35.00 µs–70.13 µs (**86.5%** spread across 6 samples)

At 1 MiB, median host Go-heap allocation per call is **136 B/op** for in-process Gusset, **2026 B/op** for `ipc` SHM `CallBuffer`, and **1048890 B/op** for pipe-copied `internal/isolate`.

*Provenance: `shm-payload-linux-amd64-go1.27.5-rust1.100.1.txt` + `pipe-payload-linux-amd64-go1.27.5-rust1.100.1.txt` — host `devbox` (Intel(R) Xeon(R) CPU @ 2.30GHz, linux/amd64), Go 1.27.5, Rust 1.100.1, recorded 2026-12-30.*

**Spin policy comparison (`SpinBalanced` vs `SpinLowCPU`).** Medians from the committed spin-policy recording (`make bench-spin-policy`), showing wall-clock `ns/op` and process CPU time `cpu-ns/op` (`CPU / wall` in parentheses is the average active core count per call).

| work per call | SpinBalanced wall | SpinBalanced CPU (cores) | SpinLowCPU wall | SpinLowCPU CPU (cores) |
| --- | ---: | ---: | ---: | ---: |
| noop | 3.52 µs | 10.04 µs (2.85×) | 85.82 µs | 107.03 µs (1.25×) |
| 1 µs | 5.14 µs | 14.38 µs (2.80×) | 87.00 µs | 109.82 µs (1.26×) |
| 1 µs | 5.62 µs | 15.84 µs (2.82×) | 87.45 µs | 111.06 µs (1.27×) |
| 12 µs | 18.88 µs | 52.69 µs (2.79×) | 103.46 µs | 128.81 µs (1.25×) |
| 17 µs | 24.73 µs | 69.99 µs (2.83×) | 104.23 µs | 132.78 µs (1.27×) |
| 124 µs | 155.46 µs | 350.72 µs (2.26×) | 269.16 µs | 296.68 µs (1.10×) |
| 1.2 ms | 1.5 ms | 1.6 ms (1.10×) | 1.5 ms | 1.5 ms (1.00×) |

**Concurrency sweep (`12 µs` work per call).** Wall-clock and CPU time per call across `1/2/4/8` concurrent callers.

| callers | SpinBalanced wall | SpinBalanced CPU | SpinLowCPU wall | SpinLowCPU CPU |
| ---: | ---: | ---: | ---: | ---: |
| 1 | 18.42 µs | 51.79 µs | 101.43 µs | 128.00 µs |
| 2 | 9.21 µs | 25.96 µs | 43.42 µs | 79.55 µs |
| 4 | 5.23 µs | 20.53 µs | 22.45 µs | 54.33 µs |
| 8 | 4.85 µs | 18.95 µs | 13.14 µs | 38.82 µs |

**Co-located goroutine wakeup latency.** Wakeup overshoot for a goroutine sleeping 200 µs alongside continuous serial Gusset calls.

| policy | wakeup overshoot | CPU time / cycle |
| --- | ---: | ---: |
| `SpinBalanced` | 564.77 µs | 2.1 ms |
| `SpinLowCPU` | 54.03 µs | 368.49 µs |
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
and the per-thread figure it works out to. On darwin/arm64 **both transports land
on the same per-thread number**, which is what makes that recording worth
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
`bench/simd_crossover_test.go` (build tag `goexperiment.simd`) runs one kernel,
sum of squares over bytes, three ways and checks that they agree.

Measured on a 4-vCPU Linux VM (`Intel(R) Xeon(R) CPU @ 2.30GHz`, AVX2), taking
6 repetitions per arm through `bench/record.sh`. The raw certified files
(`simd-ring-multiversion.txt`, `simd-native.txt`, `simd-sse2.txt`, and
`simd-copyin-linux-amd64-go1.27.0-rust1.100.1.txt`) live under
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
<!-- BENCHPLOT-SIMD:END -->

- **For vectorizable kernels, try Go SIMD first.** When input bytes start in Go
  memory (`Gusset (copy)` with a reusable buffer, or `GussetCopyIn` allocating
  and freeing a `Buffer` per call), copying a large slice into a Rust `Buffer`
  adds real cost — at 1 MiB on this host, `GOEXPERIMENT=simd` stays ahead of
  both copy-in modes because there is no boundary or input copy to pay.
- **Zero-copy `Buffer` ownership changes the crossover.** When the input bytes
  already live in a Rust-owned `Buffer` (`Gusset (zero-copy)`), the multiversioned
  Rust kernel pulls well ahead of Go SIMD from 64 KiB upward. Note that Rust only
  vectorizes cleanly when `ctx.check()` runs once per 4 KiB chunk rather than
  inside the inner byte loop; see [adoption](adoption.md#4-use-the-handle) for
  the chunked and runtime-dispatch patterns.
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
make build
GOEXPERIMENT=simd go test ./bench -run '^TestSIMDSumSquaresMatchesScalarAndRust$' -count=1
GOEXPERIMENT=simd RECORD_DIR=. RECORD_PKG=./bench bench/record.sh bench/results/linux-amd64-vm/simd-ring-multiversion.txt 1s 6 '^BenchmarkSumSquares$'
make docs
```

---

## When it is the wrong tool

| Situation | Use instead |
| --- | --- |
| Per-call work under ~10 µs | Pure Go, or raw cgo |
| A data-parallel kernel whose input starts in Go memory and stays below the copy-included SIMD crossover (see the generated SIMD table above) | Pure Go with `simd` (Go 1.27, `GOEXPERIMENT=simd`); see above |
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
