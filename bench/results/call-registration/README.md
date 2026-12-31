# Synchronous calls register their waiter with their ticket (PR #313)

Two interleaved recordings from `bench/record.sh` with `RECORD_VARIANTS`, 20
rounds of `-benchtime=1s`, variant order alternating by round, on a 4-CPU Linux
VM. Every variant links the same Rust archive; only Go code differs. The file
headers carry each variant's commit.

`BenchmarkGussetCallParallel` and `BenchmarkDeadlineExpiry` are significantly
faster in both recordings. `DeadlineExpiry` never submits a job, so its gain is a
shorter early return. Serial calls, `Submit`/`Wait` and the buffer paths show no
significant wall-time change. No allocation count or size changes.

`ab-linux-amd64-2026-12-30.txt`:

```
                            │    base     │                cand                │
                            │   sec/op    │   sec/op     vs base               │
GussetCallNoop-4              2.675µ ± 3%   2.649µ ± 3%       ~ (p=0.208 n=20)
GussetCallParallel-4          2.086µ ± 1%   2.017µ ± 1%  -3.28% (p=0.000 n=20)
GussetSubmitWait-4            2.669µ ± 1%   2.658µ ± 2%       ~ (p=0.551 n=20)
GussetBufferLarge-4           38.15µ ± 7%   39.43µ ± 6%       ~ (p=0.529 n=20)
GussetBufferLargeZeroCopy-4   8.395µ ± 2%   8.434µ ± 1%       ~ (p=0.490 n=20)
DeadlineExpiry-4              33.73n ± 0%   31.62n ± 0%  -6.27% (p=0.000 n=20)
geomean                       2.332µ        2.303µ       -1.23%

                            │    base     │                cand                │
                            │ cpu-sec/op  │ cpu-sec/op   vs base               │
GussetCallNoop-4              7.945µ ± 2%   7.849µ ± 2%       ~ (p=0.174 n=20)
GussetCallParallel-4          5.597µ ± 2%   5.327µ ± 1%  -4.82% (p=0.000 n=20)
GussetSubmitWait-4            7.909µ ± 2%   7.848µ ± 2%       ~ (p=0.743 n=20)
GussetBufferLarge-4           103.2µ ± 5%   106.0µ ± 7%       ~ (p=0.583 n=20)
GussetBufferLargeZeroCopy-4   24.77µ ± 1%   24.79µ ± 2%       ~ (p=0.449 n=20)
geomean                       15.52µ        15.39µ       -0.83%
```

`ab-control-linux-amd64-2026-12-30.txt` was recorded first. `aa` is the base
checkout again, as a control. `raw` is the pull request as proposed, with a
test-only hook on the handle mutex; `cand` is without the hook.

```
                            │    base     │                cand                │                raw                 │                 aa                 │
                            │   sec/op    │   sec/op     vs base               │   sec/op     vs base               │   sec/op     vs base               │
GussetCallNoop-4              2.753µ ± 3%   2.705µ ± 2%       ~ (p=0.410 n=20)   2.695µ ± 4%       ~ (p=0.110 n=20)   2.770µ ± 3%       ~ (p=0.473 n=20)
GussetCallParallel-4          2.096µ ± 2%   2.007µ ± 2%  -4.22% (p=0.000 n=20)   2.038µ ± 3%  -2.74% (p=0.011 n=20)   2.101µ ± 2%       ~ (p=0.551 n=20)
GussetSubmitWait-4            2.723µ ± 5%   2.719µ ± 4%       ~ (p=0.867 n=20)   2.714µ ± 4%       ~ (p=0.659 n=20)   2.745µ ± 3%       ~ (p=0.825 n=20)
GussetBufferLargeZeroCopy-4   8.631µ ± 4%   8.783µ ± 5%       ~ (p=0.794 n=20)   8.444µ ± 4%       ~ (p=0.327 n=20)   8.591µ ± 5%       ~ (p=0.910 n=20)
DeadlineExpiry-4              34.10n ± 1%   31.68n ± 1%  -7.10% (p=0.000 n=20)   31.70n ± 1%  -7.04% (p=0.000 n=20)   34.02n ± 1%       ~ (p=0.973 n=20)
geomean                       1.358µ        1.326µ       -2.34%                  1.319µ       -2.91%                  1.361µ       +0.19%

                            │    base     │                cand                │                raw                 │                 aa                 │
                            │ cpu-sec/op  │ cpu-sec/op   vs base               │ cpu-sec/op   vs base               │ cpu-sec/op   vs base               │
GussetCallNoop-4              8.067µ ± 2%   7.954µ ± 2%       ~ (p=0.213 n=20)   7.900µ ± 3%  -2.07% (p=0.049 n=20)   8.140µ ± 3%       ~ (p=0.620 n=20)
GussetCallParallel-4          5.664µ ± 4%   5.365µ ± 3%  -5.29% (p=0.005 n=20)   5.555µ ± 4%       ~ (p=0.224 n=20)   5.554µ ± 4%       ~ (p=0.846 n=20)
GussetSubmitWait-4            8.025µ ± 4%   7.971µ ± 4%       ~ (p=0.825 n=20)   7.956µ ± 3%       ~ (p=0.433 n=20)   8.015µ ± 2%       ~ (p=0.733 n=20)
GussetBufferLargeZeroCopy-4   25.42µ ± 4%   25.74µ ± 5%       ~ (p=0.693 n=20)   24.77µ ± 4%       ~ (p=0.250 n=20)   25.28µ ± 4%       ~ (p=0.794 n=20)
geomean                       9.826µ        9.673µ       -1.56%                  9.643µ       -1.85%                  9.782µ       -0.44%
```

Reproduce either table with `benchstat -col 'variant@(base cand)' FILE`.
