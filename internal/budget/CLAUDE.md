# budget

Read README.md in this directory before changing this package. Fix it in the same change if the code it names has moved.

- Money is `int64` micro-dollars. Never introduce a float into a hold, a limit or spend.
- Every successful `Monthly.Reserve` is followed by exactly one `Monthly.Settle` with the original `Reservation`, on every path.

@README.md
