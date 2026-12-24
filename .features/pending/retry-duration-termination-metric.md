Description: Count retries that `backoff.maxDuration` stops
Authors: [Herik Webb](https://github.com/herikwebb)
Component: Telemetry
Issues: 16856

The new `retry_strategy_terminations_total` counter counts retries that would otherwise run but that `backoff.maxDuration` stops, either because the deadline has passed or because the next back-off would pass it.
The bounded `reason` attribute distinguishes `MaxDurationExceeded` from `BackoffWouldExceedMaxDuration`, and the `namespace` attribute identifies the Workflow namespace.
Argo reserves controller metric names, including `retry_strategy_terminations_total`, regardless of case.
Before upgrading, check custom metric names for conflicts after variable substitution.
Because active Workflows can retain the old names in stored templates, let affected Workflows finish on the old controller before you rename conflicting metrics for new runs.
