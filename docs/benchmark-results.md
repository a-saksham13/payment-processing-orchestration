# Recorded benchmark results

This page records two local experiments that use different configurations. They are useful project snapshots, not production capacity claims. Do not compare their raw rates as if the test conditions were identical.

## 1. Latest full E2E run — December 16, 2026

**Result: PASS.** This run exercised the complete Windows/PostgreSQL E2E workflow and included a repeated load-test sweep.

### Environment

| Item | Value |
|---|---|
| Run | `20261216-140656-451` |
| Operating system | Windows 10.0.26300.0 |
| PowerShell | 5.1.26100.10248 |
| Go | `go1.27.4 windows/amd64` |
| Docker | `29.10.2` |
| Storage | PostgreSQL 16 via Docker Compose |
| API | Loopback, dynamically selected port |
| Workload | Successful simulated card payment, automatic capture, INR 49,900 minor units |
| Warm-up | 3 seconds per repetition |
| Measurement | 10 seconds per repetition |
| Repetitions | 3 per concurrency level |
| Concurrency | 1, 5 and 10 workers |

### Median results

| Workers | Successful payments across 3 runs | Failed payments | Payments/sec (median) | P50 (ms) | P95 (ms) | P99 (ms) | Create P99 (ms) | Confirm P99 (ms) |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 930 | 0 | 31.20 | 31.35 | 38.51 | 47.87 | 9.29 | 38.58 |
| 5 | 2,754 | 0 | 94.90 | 51.58 | 61.57 | 73.38 | 12.29 | 62.83 |
| 10 | 2,623 | 0 | 85.30 | 116.39 | 136.28 | 151.20 | 20.28 | 140.26 |

The median P99 ranges across the three individual measurements were:

| Workers | Lowest observed P99 (ms) | Highest observed P99 (ms) |
|---:|---:|---:|
| 1 | 41.57 | 50.31 |
| 5 | 71.54 | 90.54 |
| 10 | 143.76 | 160.41 |

### Interpretation

- Throughput increased from one to five workers, but fell slightly at ten workers.
- P99 latency rose as concurrency increased, especially at ten workers.
- Confirmation requests account for most of the end-to-end tail latency in these runs.
- The values indicate a useful follow-up area for profiling the local system; they do not identify a single bottleneck by themselves.
- The benchmark uses a local simulated processor and the API/load generator share a machine. It does not indicate how a real PSP or bank integration would perform.

### E2E coverage

The runner reported PASS for Go unit tests, race tests, vet, PostgreSQL-tagged integration tests, API/receiver/load-test builds, PostgreSQL startup, idempotency replay and fingerprint conflicts, successful and declined payment scenarios, simulated additional authentication, manual confirmation and partial capture, cancellation, ambiguous authorization reconciliation, injected authorization/capture/refund response-loss recovery, webhook fan-out/retry/dead-letter/replay, refund accounting, settlement and payout invariants, persistence across API restart, Prometheus metrics, and the benchmark sweep.

The final checks also passed: outbox pending/processing count reached zero; no PaymentIntents remained in `processing`; no refunds remained pending; no unbalanced journals were found; and no unexpected reconciliation worker errors were logged.

The full evidence bundle was generated as `PayRail-E2E-Results-20261216-140656-451.zip` by the E2E runner. It is not included in this source repository.

## 2. Earlier exploratory in-memory run — December 8, 2026

This earlier experiment used an in-memory repository, five-second measurements, one run per concurrency value, Go 1.23.2 and the same machine for API and load-test client. It is retained as historical context only.

| Workers | Successful payments | Failed payments | Payments/sec | P50 (ms) | P95 (ms) | P99 (ms) | Max (ms) |
|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 4,013 | 0 | 802.45 | 0.77 | 3.88 | 6.20 | 15.46 |
| 5 | 7,763 | 0 | 1,552.29 | 2.65 | 7.64 | 11.48 | 34.77 |
| 10 | 10,339 | 0 | 2,066.89 | 3.90 | 11.71 | 17.41 | 44.93 |
| 25 | 11,065 | 0 | 2,211.21 | 9.85 | 24.19 | 34.73 | 74.27 |
| 50 | 11,495 | 0 | 2,297.40 | 20.82 | 40.93 | 52.05 | 136.73 |

The earlier run showed diminishing throughput gains and rising tail latency as concurrency increased. Because it used in-memory storage, a shorter single repetition and a different Go/tooling environment, it is not directly comparable with the December 16 PostgreSQL run.

## 3. Reproduction

Follow [`benchmarking.md`](benchmarking.md) for the current command-line options and the Windows E2E runner. Keep the environment and storage mode consistent when comparing future builds. Retain the raw per-repetition JSON and summary CSV/JSON alongside any benchmark conclusion.
