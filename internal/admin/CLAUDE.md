# admin

Read README.md in this directory before changing this package. Fix it in the same change if the code it names has moved.

- Every route sits behind `requireToken`; never add one outside it.
- A change to a team or key also invalidates the gateway's key cache (`Authenticator.InvalidateTeam`, `Authenticator.Invalidate`).
- Money is `int64` micro-dollars in requests and responses; never return a key hash, and the plaintext key only on create.

@README.md
