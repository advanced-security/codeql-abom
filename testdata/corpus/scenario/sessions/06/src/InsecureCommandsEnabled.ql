/**
 * @name Workflow re-enables unsecure commands
 * @description Enabling unsecure workflow commands allows step output to alter environment variables and the path.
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
  value = env.getEnvVarValue("ACTIONS_ALLOW_UNSECURE_COMMANDS") and
  (
    value.getValue().toLowerCase() = "true" or
    value.getValue().toLowerCase().regexpMatch("\\$\\{\\{\\s*(true|'true')\\s*\\}\\}")
  )
select value, "Unsecure workflow commands are enabled."
