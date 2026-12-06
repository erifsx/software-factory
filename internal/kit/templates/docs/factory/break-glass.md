# Break glass: recovering from lost signing keys

Frame changes need a signature from a key in `.factory/allowed_signers`, read
from the base branch. If every enrolled key is lost, no frame change can be
ratified, including the one that enrolls new keys. Recover like this:

1. A repo admin temporarily removes `factory/frame` from the required status
   checks in the branch ruleset.
2. The admin merges a pull request that rewrites `.factory/allowed_signers`
   with the new keys (`factory keys add`). It still needs a normal approving
   review.
3. The admin restores `factory/frame` as a required status check.
4. Expect a `[signers]` audit issue from the post-merge audit: the signers
   changed without a valid signature. Close it with a note that links the
   recovery pull request.

Enroll at least two keys per owner (for example 1Password and a Mac hardware
key) so that losing one key never needs this procedure.
