/**
 * @name Workflow-wide id-token: write
 * @description A workflow-wide id-token write permission allows inheriting jobs to mint OIDC tokens.
 * @kind problem
 * @problem.severity recommendation
 * @security-severity 5.5
 * @precision high
 * @id acme/workflow-wide-id-token
 * @tags security
 *       external/cwe/cwe-250
 */

import actions
import codeql.actions.ast.internal.Ast
import codeql.actions.ast.internal.Yaml

from Workflow workflow, ScalarValue value
where
  workflow.getPermissions().(PermissionsImpl).getNode().(YamlMapping).lookup("id-token") =
    value.(ScalarValueImpl).getNode() and
  value.getValue() = "write"
select value, "Workflow grants id-token write permission to jobs by default."
