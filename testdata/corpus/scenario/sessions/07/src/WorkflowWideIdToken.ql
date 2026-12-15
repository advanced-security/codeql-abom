/**
 * @name Workflow-wide id-token: write
 * @description Workflow-level id-token write permission allows jobs to mint OIDC tokens.
 * @kind problem
 * @problem.severity recommendation
 * @security-severity 5.5
 * @precision high
 * @id acme/workflow-wide-id-token
 * @tags security
 *       external/cwe/cwe-250
 */

import actions
import codeql.actions.ast.internal.Yaml

from Workflow workflow, YamlMapping mapping, YamlScalar token, ScalarValue value
where
  mapping.getLocation() = workflow.getPermissions().getLocation() and
  token = mapping.lookup("id-token") and
  token.getValue() = "write" and
  value.getLocation() = token.getLocation()
select value, "Workflow grants id-token write permission."
