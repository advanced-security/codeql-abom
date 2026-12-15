# Self-hosted runner reached by an untrusted trigger

## Overview

Reports "This self-hosted runner can be reached by an untrusted trigger." on a self-hosted runner label selected by a job in a workflow started by a pull request or a comment on one. Persistent self-hosted runners can retain attacker-controlled code between jobs. This includes pull request, pull request target, issue comment, pull request review, review comment, and review thread events.

## Recommendation

Run jobs that untrusted events start on GitHub-hosted runners, or on ephemeral self-hosted runners.

## Example

A comment can start this job on a self-hosted runner even though the job checks the comment and issue:

```yaml
on:
  issue_comment:
    types: [created]
jobs:
  deploy:
    if: >-
      ${{ github.event.issue.pull_request &&
          contains(github.event.comment.body, '/deploy') }}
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

The query recognizes the `self-hosted` label, including statically resolved matrix labels, and follows local reusable workflow calls. Custom labels or runner groups alone do not establish whether a runner is self-hosted. The workflow syntax does not establish whether a self-hosted runner is ephemeral, so those runners are also reported.

## References

- [GitHub Actions: self-hosted runners](https://docs.github.com/en/actions/concepts/runners/self-hosted-runners)
- [GitHub Actions: secure use reference](https://docs.github.com/en/actions/reference/security/secure-use)
- [CWE-284: Improper Access Control](https://cwe.mitre.org/data/definitions/284.html)
