# AGENTS.md

# Development workflow
* Pull requests:
  * Request a review from `@OrpheusReview` on every PR.
  * Before merging, wait for CI to pass and `@OrpheusReview` to finish reviewing the latest commit. The only exception to the review requirement is for final fixes after round 7.
* PR reviews:
  * Wait for the review to finish before pushing changes. Pushing changes mid-review cancels it and requires a new review request.
  * Evaluate every comment and fix valid issues. Push the fixes, reply to each comment and resolve each thread. Explain any decisions to decline feedback.
  * If you pushed changes after rounds 1–6, request another review after resolving all threads. If it is unchanged, the completed review still applies.
  * Aim for a review with no findings. Stop after 7 rounds per PR. After round 7, push only fixes for the remaining feedback and wait for CI to pass. Put any other changes in a separate PR.
