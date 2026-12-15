/**
 * @name Self-hosted runner reached by an untrusted trigger
 * @description Pull requests or comments can reach a self-hosted runner and persist changes on its machine.
 * @kind problem
 * @problem.severity warning
 * @security-severity 7.0
 * @precision medium
 * @id acme/self-hosted-runner-untrusted-trigger
 * @tags security
 *       external/cwe/cwe-284
 */

import actions
import codeql.actions.ast.internal.Ast
import codeql.actions.ast.internal.Yaml

/** Gets a self-hosted label used by the job's runs-on field. */
predicate selfHostedLabel(Job job, ScalarValue label) {
  exists(YamlMappingLikeNode runsOn |
    runsOn = job.(JobImpl).getNode().lookup("runs-on").(YamlMappingLikeNode) and
    (
      label.(ScalarValueImpl).getNode() = runsOn.getNode(_) and
      not label.(ScalarValueImpl).getNode() = runsOn.getNode("group")
      or
      label.(ScalarValueImpl).getNode() = runsOn.getNode("labels").(YamlMappingLikeNode).getNode(_)
    ) and
    (
      label.getValue().trim().toLowerCase() = "self-hosted"
      or
      exists(MatrixExpressionImpl expr |
        expr.getParentNode() = label and
        expr.getLiteralValues().trim().toLowerCase() = "self-hosted"
      )
    )
  )
}

from Job job, ScalarValue label, Event event
where
  selfHostedLabel(job, label) and
  event = job.getATriggerEvent() and
  event.getName() =
    [
      "pull_request", "pull_request_target", "issue_comment", "pull_request_review",
      "pull_request_review_comment", "pull_request_review_thread"
    ]
select label, "Self-hosted runner can be reached by an untrusted pull request or comment."
