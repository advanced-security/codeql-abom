/**
 * @name Workflow-wide id-token: write
 * @description Workflow-level id-token write permission allows jobs to mint OIDC tokens by default.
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

from Workflow workflow, Permissions permissions, ScalarValue value, YamlMapping mapping
where
  permissions = workflow.getPermissions() and
  mapping.getLocation() = permissions.getLocation() and
  mapping.lookup("id-token").getLocation() = value.getLocation() and
  value.getValue() = "write"
select value, "Workflow grants id-token: write to all jobs by default."
