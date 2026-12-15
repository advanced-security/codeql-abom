# Spoofable bot check on workflow actors

## Overview

An `if` condition that trusts `github.actor` or `github.triggering_actor` because it equals a bot account can be spoofed: these actors are not necessarily the pull request author. The same applies to a `startsWith` check on `github.actor`. The query reports these conditions with the message "Bot check trusts github.actor instead of the pull request author." Checks that exclude the bot or prefix, including those inside a negated group, are not reported.

## Recommendation

Check who opened the pull request, `github.event.pull_request.user.login`, rather than who triggered the run.

## Example

These conditions trust the actor that triggered the run or a prefix of the actor's name:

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

A negated group excludes the bot and is not reported:

```yaml
if: ${{ !(success() && github.actor == 'dependabot[bot]') }}
```

## References

- [GitHub Actions contexts: github context](https://docs.github.com/en/actions/reference/workflows-and-actions/contexts#github-context)
- [CWE-290: Authentication Bypass by Spoofing](https://cwe.mitre.org/data/definitions/290.html)
