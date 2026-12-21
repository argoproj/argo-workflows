Description: Per-workflow duty cycle for completion-triggered reconciliation
Authors: [droctothorpe](https://github.com/droctothorpe)
Component: General
Issues: 17244

When you enable `COMPLETED_REQUEUE_TIME_MS`, the controller uses each workflow's smoothed reconciliation duration to increase completion delays for expensive workflows.
The controller collects duty-cycle timing and utilization samples only while this setting is enabled.
Set `COMPLETED_REQUEUE_DUTY_CYCLE_PERCENT` to an integer from `1` to `100` to target a percentage of one worker's time per workflow; the default is `20`, and `100` adds no gap beyond `COMPLETED_REQUEUE_TIME_MS`.
The delay stays between `COMPLETED_REQUEUE_TIME_MS` and `DEFAULT_REQUEUE_TIME`, and `DEFAULT_REQUEUE_TIME` wins if it is the lower of the two.
Completions that arrive while an earlier one waits for its reconciliation share that reconciliation.
The delay for a completion that arrives during a reconciliation starts when that reconciliation ends, so it can wait longer than `DEFAULT_REQUEUE_TIME` in total.
The `workflow_completion_requeue_delay` and `workflow_reconcile_utilization` histograms report the requested delays, one per shared request, and observed per-workflow worker utilization without workflow-name or UID labels.
