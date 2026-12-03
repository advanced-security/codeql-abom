# Self-hosted runner reached by an untrusted trigger

## Overview

This query reports a job selecting the `self-hosted` runner label when its
workflow can be started by a pull request or a comment or review on one. A
self-hosted runner can retain code or other state from one job to the next,
letting an untrusted workflow starter persist code on the machine. The message
is: `A self-hosted runner can be reached by an untrusted trigger.`

The query recognizes literal `self-hosted` labels case-insensitively, including
labels in `runs-on` arrays and mappings. It does not resolve expressions or
determine whether a runner is ephemeral. Event filters and job conditions do
not suppress an alert.

## Recommendation

Run jobs that untrusted events start on GitHub-hosted runners, or on ephemeral self-hosted runners.

## Example

An issue comment can start this job on a self-hosted runner, even with a
condition restricting the comment:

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

- [GitHub Actions events that trigger workflows](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows)
- [Security hardening for GitHub Actions](https://docs.github.com/en/actions/security-for-github-actions/security-guides/security-hardening-for-github-actions)
- [CWE-284: Improper Access Control](https://cwe.mitre.org/data/definitions/284.html)
