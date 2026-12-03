# Spoofable bot check on github.actor

## Overview

This query reports `if` conditions that trust a bot based on `github.actor`.
The actor is the account that caused the run, not necessarily the pull request
author, so a person can cause a bot pull request to run their own changes with
bot trust. The query reports: `Bot trust based on github.actor can be spoofed.`

## Recommendation

Check who opened the pull request, `github.event.pull_request.user.login`,
rather than who triggered the run. Ensure the workflow is running on a pull
request event before relying on that field.

## Example

This job trusts the account that triggered the run:

```yaml
jobs:
  metadata:
    runs-on: ubuntu-latest
    if: ${{ github.actor == 'dependabot[bot]' }}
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
