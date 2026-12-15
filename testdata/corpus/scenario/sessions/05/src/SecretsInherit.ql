/**
 * @name Reusable workflow call passes secrets: inherit
 * @description Passing all available secrets to a reusable workflow can expose secrets it does not need.
 * @kind problem
 * @problem.severity recommendation
 * @security-severity 4.0
 * @precision very-high
 * @id acme/secrets-inherit
 * @tags security
 *       external/cwe/cwe-200
 */

import actions
import codeql.actions.ast.internal.Ast
import codeql.actions.ast.internal.Yaml

from ExternalJob job, ScalarValue value
where
  job.(JobImpl).getNode().(YamlMapping).lookup("secrets") =
    value.(ScalarValueImpl).getNode() and
  value.getValue() = "inherit"
select value, "Reusable workflow call inherits all available secrets."
