# Spoofable bot check on run actors

## Overview

This query reports `if` conditions that compare `github.actor` or
`github.triggering_actor` with a bot account, or check whether either starts
with a recognized bot name. These run actors need not be the pull request
author, so a person can cause a bot pull request to run with bot trust. The
query reports: `Bot trust based on a run actor can be spoofed.`

## Recommendation

Check who opened the pull request, `github.event.pull_request.user.login`,
rather than who triggered the run. Ensure the workflow is running on a pull
request event before relying on that field.

## Example

These conditions trust a run actor rather than the pull request author:

```yaml
jobs:
  metadata:
    runs-on: ubuntu-latest
    if: github.triggering_actor == 'dependabot[bot]'
    steps:
      - run: echo metadata
```

```yaml
jobs:
  metadata:
    runs-on: ubuntu-latest
    if: startsWith(github.actor, 'dependabot')
    steps:
      - run: echo metadata
```

Check the pull request author instead:

```yaml
jobs:
  metadata:
    runs-on: ubuntu-latest
    if: github.event.pull_request.user.login == 'dependabot[bot]'
    steps:
      - run: echo metadata
```

## References

- [GitHub Actions contexts](https://docs.github.com/en/actions/reference/workflows-and-actions/contexts#github-context)
- [CWE-290: Authentication Bypass by Spoofing](https://cwe.mitre.org/data/definitions/290.html)
