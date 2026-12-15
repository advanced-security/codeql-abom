# Spoofable bot check on github.actor

## Overview

An `if` condition that trusts `github.actor` because it equals a bot account can be spoofed: the actor is whoever last caused the run, not necessarily the pull request author. The query reports such conditions with the message "Bot check trusts github.actor instead of the pull request author." Comparisons that exclude the bot, including those inside a negated group, are not reported.

## Recommendation

Check who opened the pull request, `github.event.pull_request.user.login`, rather than who triggered the run.

## Example

This job trusts the actor that triggered the run:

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
if: github.event.pull_request.user.login == 'dependabot[bot]'
```

A negated group excludes the bot and is not reported:

```yaml
if: ${{ !(success() && github.actor == 'dependabot[bot]') }}
```

## References

- [GitHub Actions contexts: github context](https://docs.github.com/en/actions/reference/workflows-and-actions/contexts#github-context)
- [CWE-290: Authentication Bypass by Spoofing](https://cwe.mitre.org/data/definitions/290.html)
