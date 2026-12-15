# Spoofable bot checks on GitHub actors

## Overview

Reports an `if` condition that trusts `github.actor` or `github.triggering_actor` because it equals a bot login or starts with a bot name. The message is "This condition trusts a spoofable GitHub actor bot check." These actors identify who initiated the run or its rerun, not necessarily who authored the pull request, so the check can give a person's changes bot trust.

## Recommendation

For pull request workflows, check who opened the pull request using `github.event.pull_request.user.login` rather than who triggered the run. Also consider whether contributors can modify the pull request after it was opened.

## Example

These checks trust the actor that caused or reran the run:

```yaml
if: github.triggering_actor == 'dependabot[bot]'
```

```yaml
if: startsWith(github.actor, 'dependabot')
```

Check the pull request author instead:

```yaml
if: github.event.pull_request.user.login == 'dependabot[bot]'
```

## References

- [GitHub Actions contexts: github.actor](https://docs.github.com/en/actions/reference/workflows-and-actions/contexts#github-context)
- [GitHub Actions expressions: startsWith](https://docs.github.com/en/actions/reference/workflows-and-actions/expressions#startswith)
- [CWE-290: Authentication Bypass by Spoofing](https://cwe.mitre.org/data/definitions/290.html)
