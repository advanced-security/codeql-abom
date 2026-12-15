# Spoofable bot check on github.actor

## Overview

Reports an `if` condition that trusts `github.actor` because it equals a bot login: "This condition trusts a spoofable github.actor bot check." The actor is whoever last caused the run, so a person can cause a bot's pull request to run their changes with the bot's trust.

## Recommendation

For pull request workflows, check who opened the pull request using `github.event.pull_request.user.login` rather than who triggered the run. Also consider whether contributors can modify the pull request after it was opened.

## Example

This job trusts the actor that caused the run:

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

- [GitHub Actions contexts: github.actor](https://docs.github.com/en/actions/reference/workflows-and-actions/contexts#github-context)
- [CWE-290: Authentication Bypass by Spoofing](https://cwe.mitre.org/data/definitions/290.html)
