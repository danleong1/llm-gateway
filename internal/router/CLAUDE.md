# router

Read README.md in this directory before changing this package. Fix it in the same change if the code it names has moved.

- Every `Breaker.Allow` that returns true must be followed by exactly one `Breaker.Record`, or half-open probe slots leak.
- Backoff applies only when retrying the same target; moving to another target is immediate.

@README.md
