# Workflow validation at startup

Before watching for reviews or recovering existing work, the connector checks
every workflow, including project-specific rules. The profile, its account and the
sandbox template must be active. The template must support the profile's harness.
Each distinct pair is checked once per pass, with up to four concurrent requests
and a 1 MiB limit per decoded catalog response. `HTTP_TIMEOUT_SECONDS` applies
to each profile or template request. Waiting for one of the four slots does
not consume the timeout. A pass takes at most two request timeouts per
group of four distinct pairs, plus local processing time.
The connector reports all confirmed invalid selections together and exits
with status 1. A timed-out lookup cannot establish compatibility. Check the
reported workflow again after the catalog recovers.
During a temporary outage it retries after five seconds. SIGTERM interrupts
the wait.
