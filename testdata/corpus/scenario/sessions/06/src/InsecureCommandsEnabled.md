# Workflow re-enables unsecure commands

## Overview

Reports `ACTIONS_ALLOW_UNSECURE_COMMANDS` set to true in a workflow, job, or step environment as "Unsecure workflow commands are enabled." This includes composite action steps, case-insensitive true values, and literal true expressions; dynamic expressions are not evaluated. Enabling this setting permits `::set-env` and `::add-path` in step output to change environment variables and the executable path.

## Recommendation

Remove the variable and write to `$GITHUB_ENV` or `$GITHUB_PATH` instead.

## Example

Non-compliant:

```yaml
- env:
    ACTIONS_ALLOW_UNSECURE_COMMANDS: true
    PATHINJ: ${{ github.event.pull_request.title }}
  run: echo "::add-path::$PATHINJ"
```

Compliant:

```yaml
- run: echo "$HOME/.local/bin" >> "$GITHUB_PATH"
```

## References

- [GitHub Actions workflow commands](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands)
