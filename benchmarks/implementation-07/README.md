# Implementation 07 benchmark artifacts

This directory contains the raw JSON reports for the historical exploratory in-memory load-test sweep summarized in [`../../docs/benchmark-results.md`](../../docs/benchmark-results.md).

Each file represents one five-second measurement at the concurrency level encoded in its filename. The API and `cmd/loadtest` client ran on the same machine. The workload used automatic capture and the deterministic simulated processor.

These files are retained for historical comparison and reproducibility. They are not production SLOs, a capacity guarantee, or a direct comparison point for the later PostgreSQL-backed repeated E2E run.
