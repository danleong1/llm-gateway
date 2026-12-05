# gateway

Read README.md in this directory and [docs/ARCHITECTURE.md](../../docs/ARCHITECTURE.md) before changing this package. Fix them in the same change if the code they name has moved.

- Every admitted request reaches `settle`, and every step that charges Redis is undone if a later admission step rejects.
- A stream can fail over only before its first chunk is written; after that, errors go in-band via `writeStreamError`.

@README.md
