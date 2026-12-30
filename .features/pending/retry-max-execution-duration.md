Description: Limit retries by total execution time
Authors: [Herik Webb](https://github.com/herikwebb)
Component: General
Issues: 16857

Use `retryStrategy.maxExecutionDuration` to limit the time main containers spend running across failed attempts.
Pod startup and retry delays do not count.
Argo checks the limit between attempts, so a running attempt can still succeed.
