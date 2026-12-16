# Implementation 14.1: load-test latency assertion stability

## Problem

The Windows E2E run failed in `TestWarmupAndMeasurementAreSeparateAndReportComponentLatencies` because the synthetic `httptest` server answered immediately. The test requires positive create and confirm latency percentiles, so extremely short request timings could be recorded as zero on a platform with a coarser effective timer resolution.

## Changes

1. The test server now adds a 2 ms delay to its simulated PaymentIntent create and confirm responses. This makes the measured component latencies reliably non-zero while keeping the test focused on warm-up/measurement separation and report aggregation.
2. `runPhase` now creates its timeout context after all worker goroutines have reached the start barrier. Previously, the timeout began while workers were still being launched, so the reported measurement window could be shorter than the configured duration under scheduler or race-detector overhead.

## Runtime impact

The first change affects only the unit-test HTTP handler. The `runPhase` change makes the benchmark timer align with the actual synchronized start of each phase; payment API behavior and lifecycle logic are unchanged.
