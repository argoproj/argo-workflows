Description: Count retries that `backoff.maxDuration` stops
Authors: [Herik Webb](https://github.com/herikwebb)
Component: Telemetry
Issues: 16856

The new `retry_strategy_terminations_total` counter counts retries that would otherwise run but that `backoff.maxDuration` stops, either because the deadline has passed or because the next back-off would pass it.
The bounded `reason` attribute distinguishes `MaxDurationExceeded` from `BackoffWouldExceedMaxDuration`, and the `namespace` attribute identifies the Workflow namespace.
`retry_strategy_terminations_total` is now a reserved controller metric name, so rename any existing custom metric with that name before upgrading.
