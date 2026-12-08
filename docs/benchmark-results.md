# PayRail exploratory benchmark results

## Scope and environment

This is one short, local exploratory sweep recorded on 2026-12-08. It is useful for seeing the throughput/latency trade-off as client concurrency increases; it is **not** a production capacity claim.

- Application: PayRail built from this project revision
- Storage: in-memory repository
- Processor: local simulated processor, successful card scenario
- Client: `cmd/loadtest`, using the HTTP API (not direct service calls)
- Go: `go1.23.2`
- `runtime.NumCPU()`: 5
- Host: same local machine ran the API and load-test client
- Payment amount: 49,900 minor INR units (₹499.00)
- Capture: automatic
- Measurement duration: 5 seconds per run
- Each concurrency level used a fresh PayRail process and a unique load-test run ID

## Results

| Concurrent workers | Successful payments | Failed payments | Payments/sec | API requests/sec | P50 (ms) | P95 (ms) | P99 (ms) | Max (ms) |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 4,013 | 0 | 802.45 | 1,605.31 | 0.77 | 3.88 | 6.20 | 15.46 |
| 5 | 7,763 | 0 | 1,552.29 | 3,105.78 | 2.65 | 7.64 | 11.48 | 34.77 |
| 10 | 10,339 | 0 | 2,066.89 | 4,137.17 | 3.90 | 11.71 | 17.41 | 44.93 |
| 25 | 11,065 | 0 | 2,211.21 | 4,430.42 | 9.85 | 24.19 | 34.73 | 74.27 |
| 50 | 11,495 | 0 | 2,297.40 | 4,612.78 | 20.82 | 40.93 | 52.05 | 136.73 |

All five runs completed without failed payment operations.

## Interpretation

- Throughput increased as concurrency increased, but gains became small between 25 and 50 workers.
- Tail latency increased substantially: P99 rose from 6.20 ms at one worker to 52.05 ms at 50 workers.
- This suggests the local application/host is approaching a saturation point for this workload. The data does not, by itself, identify the exact bottleneck.
- The API is using in-memory storage and a simulated processor. PostgreSQL query costs, network latency to a real PSP, TLS, bank processing, webhook delivery, and production infrastructure are not represented.
- The API and load generator share a machine, so they compete for CPU and memory.
- Each measurement is only five seconds and was run once. A more rigorous benchmark would include warm-up, several repetitions, medians and confidence intervals, CPU/memory profiles, and a PostgreSQL-backed run.

Do not conclude that 50 workers is optimal or that PayRail can sustain the measured rate in production. Treat these results as a baseline for the next experiment.

## Reproducing the sweep

Start a fresh PayRail process for each concurrency level so in-memory state does not grow across the whole sweep. For example:

```bash
go build -o payrail ./cmd/payrail

go run ./cmd/loadtest -duration 30s -concurrency 1  -json results-c1.json
# Restart PayRail, then repeat with 5, 10, 25, and 50 workers.
```

The load-test tool generates a unique run ID and includes it in every idempotency key. That prevents a later benchmark invocation from replaying an earlier run's cached HTTP response.
