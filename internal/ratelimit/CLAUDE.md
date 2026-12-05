# ratelimit

Read README.md in this directory before changing this package. Fix it in the same change if the code it names has moved.

- Every bucket a request draws from is charged in one `Limiter.Take` call: all or none, inside `take.lua`.
- Scripts use Redis `TIME`, never a gateway clock, and every key keeps the `rl:{<team>}` hash tag.

@README.md
