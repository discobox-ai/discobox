# GitHub repository monitor

One [built-in](../DESIGN.md#built-ins-written-in-go) run polls one repository.
Conditional REST probes determine which GraphQL activity and pull request
queries and which Actions reads to perform. Probe watched heads separately
because a check can finish without updating its pull request. Repository-wide
CI events come from Actions runs. Per-head check events are for watched PRs.

## Progress across polls

The first successful baseline records existing activity quietly. A test
starting in the past supplies its own baseline. A newly selected existing PR
starts quietly even on a later poll.

REST can expose changes before the search index does. Repeat overlapping
searches until a completed pass started far enough after the last observed
change. Retain reported IDs across that overlap to suppress duplicates. Page
progress allows a partial pass to continue without treating it as complete.

Search bounds use GitHub's response clock. Rate limits and polling delays
set a local `NotBefore` so the runner can return without reporting a failure.
The client reserves capacity for the sandbox user's own GitHub calls.
