/**
 * @name Workflow re-enables unsecure commands
 * @description Enabling unsecure commands lets step output change environment variables and the executable path.
 * @kind problem
 * @problem.severity error
 * @security-severity 8.0
 * @precision very-high
 * @id acme/insecure-commands-enabled
 * @tags security
 *       external/cwe/cwe-78
 */

import actions

from Env env, ScalarValue value, string text
where
  value = env.getEnvVarValue("ACTIONS_ALLOW_UNSECURE_COMMANDS") and
  text = value.getValue().toLowerCase() and
  (text = "true" or text.regexpMatch("\\$\\{\\{\\s*(true|'true')\\s*\\}\\}"))
select value, "Unsecure workflow commands are enabled."
