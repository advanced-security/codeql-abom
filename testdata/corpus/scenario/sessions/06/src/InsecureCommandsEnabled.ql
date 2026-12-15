/**
 * @name Workflow re-enables unsecure commands
 * @description Re-enabling unsecure commands lets step output change environment variables and the path.
 * @kind problem
 * @problem.severity error
 * @security-severity 8.0
 * @precision very-high
 * @id acme/insecure-commands-enabled
 * @tags security
 *       external/cwe/cwe-78
 */

import actions

from Env env, ScalarValue value
where
  (env = any(Workflow workflow).getEnv() or
    env = any(Job job).getEnv() or
    exists(Step step |
      env = step.getEnv() and
      exists(step.getEnclosingWorkflow())
    )) and
  value = env.getEnvVarValue("ACTIONS_ALLOW_UNSECURE_COMMANDS") and
  (
    value.getValue().toLowerCase() = "true" or
    value.getValue().toLowerCase().regexpMatch("\\$\\{\\{\\s*true\\s*\\}\\}")
  )
select value, "Workflow enables unsecure commands."
