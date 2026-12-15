# Self-hosted runner reached by an untrusted trigger

## Overview

This query reports jobs with an explicit `self-hosted` runner label when a pull request or a comment on one can trigger the workflow. A persistent runner can retain code or other changes for later jobs. The result message is: "Self-hosted runner can be reached by an untrusted pull request or comment."

Runner configuration is not available in the workflow, so the query cannot tell whether a self-hosted runner is ephemeral. It also cannot identify self-hosted runners selected only by custom labels or a runner group.

## Recommendation

Run jobs that untrusted events start on GitHub-hosted runners, or on ephemeral self-hosted runners.

## Example

This comment-triggered job uses a self-hosted runner:

```yaml
on:
  issue_comment:
    types: [created]
jobs:
  deploy:
    if: github.event.issue.pull_request && contains(github.event.comment.body, '/deploy')
    runs-on: [self-hosted, production]
    steps:
      - run: echo deploy
```

Use a GitHub-hosted runner instead:

```yaml
on: [push, pull_request]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo test
```

## References

- [GitHub: Secure use of self-hosted runners](https://docs.github.com/en/actions/reference/security/secure-use#hardening-for-self-hosted-runners)
- [GitHub: Events that trigger workflows](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows)
