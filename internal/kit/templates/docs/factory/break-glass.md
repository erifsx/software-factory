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

## Residual risks

`factory/frame` is a check run that only the "GitHub Actions" app can create,
and the branch ruleset should require it from that source. Any workflow in the
repository runs as that same app, so:

- Automation and agent tokens, including the factory daemon's PAT, must not
  have the Workflows permission. Otherwise a pull request can add a workflow
  that posts a fake `factory/frame` check, and the frame means nothing.
- On GitHub Team or Enterprise, also add a push ruleset that restricts
  `.github/workflows/**` to the frame owner.
- A repo admin can always bypass the frame (that is what this page relies on).
  The post-merge audit makes such bypasses visible; it cannot prevent them.
