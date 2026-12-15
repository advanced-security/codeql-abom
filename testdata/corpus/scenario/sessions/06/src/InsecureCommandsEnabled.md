# Workflow re-enables unsecure commands

## Overview

Setting `ACTIONS_ALLOW_UNSECURE_COMMANDS` to true in a workflow, job, or step re-enables the deprecated `::set-env` and `::add-path` commands. Output from a step can then alter environment variables or the path. The query reports literal true values, including quoted values and the expression `${{ true }}`, with the message: "Workflow enables unsecure commands." It does not evaluate dynamic expressions.

## Recommendation

Remove the variable and write to `$GITHUB_ENV` or `$GITHUB_PATH` instead.

## Example

This step enables the deprecated commands:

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

- [GitHub Actions workflow commands: environment files](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands#environment-files)
- [GitHub Actions: deprecating set-env and add-path](https://github.blog/changelog/2020-10-01-github-actions-deprecating-set-env-and-add-path-commands/)
