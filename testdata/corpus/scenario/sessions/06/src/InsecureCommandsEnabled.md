# Workflow re-enables unsecure commands

## Overview

Setting `ACTIONS_ALLOW_UNSECURE_COMMANDS` to true in a workflow, job, or step
(including a composite-action step) enables the legacy `::set-env` and
`::add-path` commands. Anything printed by
a step can then alter environment variables or the path. This query reports
statically true values with `Unsecure workflow commands are enabled.` It
recognizes case-insensitive literal values and literal true expressions, but
does not resolve values from other expressions.

## Recommendation

Remove the variable and write to `$GITHUB_ENV` or `$GITHUB_PATH` instead.

## Example

This step enables the legacy command and inserts untrusted input into the path:

```yaml
- env:
    ACTIONS_ALLOW_UNSECURE_COMMANDS: true
    PATHINJ: ${{ github.event.pull_request.title }}
  run: echo "::add-path::$PATHINJ"
```

Use the environment file instead:

```yaml
- run: echo "$HOME/.local/bin" >> "$GITHUB_PATH"
```

## References

- [GitHub Actions workflow commands](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands)
- [CWE-78: OS Command Injection](https://cwe.mitre.org/data/definitions/78.html)
